package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestFeishuRegistrationFlowAndRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Errorf("unexpected query params on agent feishu endpoint: %q", r.URL.RawQuery)
		}
		if r.Header.Get("X-Make-Source") != "cli" {
			t.Errorf("missing X-Make-Source=cli")
		}
		if r.Header.Get("X-Dry-Run") != "" {
			t.Errorf("unexpected X-Dry-Run header on agent feishu endpoint")
		}
		if r.Header.Get("X-Make-App-Key") != "demo_beta_" {
			t.Errorf("unexpected X-Make-App-Key: %q", r.Header.Get("X-Make-App-Key"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path + "|" + r.Header.Get("X-Make-Target") {
		case "/agent/v1/feishu-registration|MakeService.CreateResource":
			var req FeishuRegistrationStartRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode start req: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.Mode != FeishuRegistrationModeCreate || req.AgentKey != "bot1" {
				t.Errorf("unexpected start req: %+v", req)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "ok",
				"data": map[string]any{
					"sessionId":         "sess_1",
					"verificationUrl":   "https://open.feishu.cn/qr/1",
					"qrVerificationUrl": "https://make.example.com/precheck/1",
					"precheckEnabled":   true,
					"expectedOrgName":   "测试企业",
					"userCode":          "ABCD-1234",
					"expiresIn":         300,
					"pollInterval":      3,
				},
			})
		case "/agent/v1/feishu-registration|MakeService.StatusResource":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "ok",
				"data": map[string]any{
					"status":                "waiting",
					"pollInterval":          2,
					"expectedOrgName":       "测试企业",
					"precheckStatus":        "mismatch",
					"precheckMismatchOrg":   "错误企业",
					"precheckMismatchCount": 1,
				},
			})
		case "/agent/v1/feishu-registration/provision|MakeService.CreateResource":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "ok",
				"data": map[string]any{
					"feishuPublishState": "published", "message": "已发布",
				},
			})
		case "/agent/v1/feishu-registration/credential|MakeService.UpdateResource":
			var req FeishuCredentialsUpdateRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode cred req: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.AppSecret == "trigger-echo-error-secret" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 400, "msg": "invalid secret " + req.AppSecret,
					"data": map[string]any{"reason": "invalid_credential"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "ok",
				"data": map[string]any{"syncedToFeishu": true, "feishuPublishState": "published"},
			})
		default:
			t.Errorf("unexpected route/target: %s | %s", r.URL.Path, r.Header.Get("X-Make-Target"))
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "tok", WithAppRole(RoleBeta), WithDryRun(true))
	ctx := context.Background()

	start, err := c.StartFeishuRegistration(ctx, FeishuRegistrationStartRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", Mode: FeishuRegistrationModeCreate,
		AvailabilityScope: &ChannelAvailabilityScope{Mode: "all", MemberIDs: []string{}, DepartmentIDs: []string{}},
	})
	if err != nil || start.SessionID != "sess_1" || !start.PrecheckEnabled || start.ExpectedOrgName != "测试企业" {
		t.Fatalf("StartFeishuRegistration failed: res=%+v err=%v", start, err)
	}
	if start.LaunchURL() != "https://make.example.com/precheck/1" {
		t.Fatalf("LaunchURL() = %q, want qrVerificationUrl", start.LaunchURL())
	}
	directOnly := &FeishuRegistrationStartResponse{VerificationURL: "https://open.feishu.cn/qr/1"}
	if directOnly.LaunchURL() != "https://open.feishu.cn/qr/1" {
		t.Fatalf("LaunchURL() fallback = %q", directOnly.LaunchURL())
	}

	poll, err := c.PollFeishuRegistration(ctx, FeishuRegistrationPollRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", SessionID: "sess_1",
	})
	if err != nil || poll.Status != FeishuRegistrationStatusWaiting ||
		poll.PrecheckStatus != FeishuPrecheckStatusMismatch ||
		poll.PrecheckMismatchOrg != "错误企业" || poll.PrecheckMismatchCount != 1 {
		t.Fatalf("PollFeishuRegistration failed: res=%+v err=%v", poll, err)
	}

	prov, err := c.SyncFeishuProvision(ctx, FeishuProvisionSyncRequest{AppKey: "demo_beta_", AgentKey: "bot1"})
	if err != nil || prov.FeishuPublishState != "published" {
		t.Fatalf("SyncFeishuProvision failed: res=%+v err=%v", prov, err)
	}

	// Secret redaction check on error (both Error() string AND inner *AgentError structured fields!).
	_, err = c.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "trigger-echo-error-secret",
	})
	var ae *AgentError
	if !errors.As(err, &ae) {
		t.Fatalf("expected structured AgentError on bad credential, got: %v", err)
	}
	if strings.Contains(err.Error(), "trigger-echo-error-secret") || strings.Contains(ae.Message, "trigger-echo-error-secret") {
		t.Fatalf("secret leaked in error or AgentError.Message: err=%v msg=%q", err, ae.Message)
	}

	// Successful credential update.
	syncTrue := true
	upd, err := c.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "fresh-secret-ok", SyncToFeishu: &syncTrue,
	})
	if err != nil || !upd.SyncedToFeishu {
		t.Fatalf("UpdateFeishuCredentials failed: res=%+v err=%v", upd, err)
	}

	// m-04: Reject missing required syncedToFeishu field as AmbiguousResponseError while accepting explicit syncedToFeishu=false.
	cEmpty := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
	cEmpty.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
		return testResponse(200, `{"code":200,"msg":"ok","data":{}}`), nil
	})
	var ambigErr *AmbiguousResponseError
	if _, err := cEmpty.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "sec",
	}); err == nil || !strings.Contains(err.Error(), "syncedToFeishu") || !errors.As(err, &ambigErr) || !ambigErr.AmbiguousSubmitOutcome() {
		t.Fatalf("expected AmbiguousResponseError for missing syncedToFeishu, got: %v", err)
	}
	cFalse := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
	cFalse.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
		return testResponse(200, `{"code":200,"msg":"ok","data":{"syncedToFeishu":false,"syncWarning":"skipped"}}`), nil
	})
	updFalse, err := cFalse.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "sec",
	})
	if err != nil || updFalse.SyncedToFeishu || updFalse.SyncWarning != "skipped" {
		t.Fatalf("expected explicit syncedToFeishu=false accepted, got res=%+v err=%v", updFalse, err)
	}

	// R5 Major #1: Real HTTP/2 server sending 200 headers then RST_STREAM during body read
	// returns AmbiguousResponseError (preserved through redaction) with zero secret leak.
	h2Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":`))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		panic(http.ErrAbortHandler)
	}))
	h2Srv.EnableHTTP2 = true
	h2Srv.StartTLS()
	defer h2Srv.Close()

	cH2 := New(h2Srv.URL, "tok", WithAppRole(RoleBeta))
	cH2.httpClient = h2Srv.Client()
	canary := "h2-rst-secret-canary-999"
	_, h2Err := cH2.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: canary,
	})
	var h2Ambig *AmbiguousResponseError
	if h2Err == nil || !errors.As(h2Err, &h2Ambig) || !h2Ambig.AmbiguousSubmitOutcome() {
		t.Fatalf("expected AmbiguousResponseError on HTTP/2 body RST_STREAM, got: %v", h2Err)
	}
	if strings.Contains(h2Err.Error(), canary) {
		t.Fatalf("HTTP/2 body RST_STREAM error leaked secret canary: %v", h2Err)
	}

	// Vault create / replace incomplete 200 receipts also wrap AmbiguousResponseError, while 409 does not.
	cVaultIncomplete := New("https://example.invalid/api/make", "tok")
	cVaultIncomplete.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
		return testResponse(200, `{"code":200,"msg":"ok","data":{}}`), nil
	})
	secVal := "vault-sec"
	_, vCreateErr := cVaultIncomplete.CreateVaultCredential(ctx, VaultCreateRequest{
		VaultScope: VaultScope{AppID: "1", AppKey: "shop_beta_", AppRole: RoleBeta},
		Category:   VaultCategoryShared, ReferenceName: "G", Target: "https://git.qtech.cn", Kind: VaultKindSecret,
		Credential: &VaultCredentialInput{Value: &secVal},
	})
	var vAmbig *AmbiguousResponseError
	if vCreateErr == nil || !errors.As(vCreateErr, &vAmbig) {
		t.Fatalf("expected AmbiguousResponseError on incomplete vault create 200 receipt, got: %v", vCreateErr)
	}
	cVault409 := New("https://example.invalid/api/make", "tok")
	cVault409.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
		return testResponse(200, `{"code":409,"msg":"downstream error: version conflict"}`), nil
	})
	_, v409Err := cVault409.ReplaceVaultCredential(ctx, VaultReplaceRequest{
		VaultScope: VaultScope{AppID: "1", AppKey: "shop_beta_", AppRole: RoleBeta},
		Category:   VaultCategoryShared, ConnectionID: "vc2_0123456789abcdef0123456789abcdef", Version: 1,
		Credential: &VaultCredentialInput{Value: &secVal},
	})
	var v409Ambig *AmbiguousResponseError
	var v409ErrTyped *VaultError
	if v409Err == nil || errors.As(v409Err, &v409Ambig) || !errors.As(v409Err, &v409ErrTyped) || !v409ErrTyped.DefiniteSubmitOutcome() {
		t.Fatalf("409 VaultError must be DefiniteSubmitOutcome without AmbiguousResponseError, got: %v", v409Err)
	}

	// R6 Major #1: Agent & Vault HTTP 200 malformed JSON / {} / null (missing code) MUST wrap AmbiguousResponseError.
	for _, rawBody := range []string{`{"code":200,"data":`, `{}`, `null`} {
		cAgentMalformed := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
		cAgentMalformed.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
			return testResponse(200, rawBody), nil
		})
		_, aErr := cAgentMalformed.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
			AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "sec",
		})
		var aAmbig *AmbiguousResponseError
		if aErr == nil || !errors.As(aErr, &aAmbig) {
			t.Fatalf("Agent HTTP 200 body %q expected AmbiguousResponseError, got: %v", rawBody, aErr)
		}

		cVaultMalformed := New("https://example.invalid/api/make", "tok")
		cVaultMalformed.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
			return testResponse(200, rawBody), nil
		})
		_, vErr := cVaultMalformed.CreateVaultCredential(ctx, VaultCreateRequest{
			VaultScope: VaultScope{AppID: "1", AppKey: "shop_beta_", AppRole: RoleBeta},
			Category:   VaultCategoryShared, ReferenceName: "G", Target: "https://git.qtech.cn", Kind: VaultKindSecret,
			Credential: &VaultCredentialInput{Value: &secVal},
		})
		var vAmbig2 *AmbiguousResponseError
		if vErr == nil || !errors.As(vErr, &vAmbig2) {
			t.Fatalf("Vault HTTP 200 body %q expected AmbiguousResponseError, got: %v", rawBody, vErr)
		}
	}

	// R6 Minor #3: Structured AgentError carrying "upstream error:" stays DefiniteSubmitOutcome().
	cAgent409 := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
	cAgent409.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
		return testResponse(409, `{"code":409,"msg":"upstream error: version conflict","data":{"reason":"version_conflict"}}`), nil
	})
	_, a409Err := cAgent409.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "sec",
	})
	var a409Typed *AgentError
	if a409Err == nil || !errors.As(a409Err, &a409Typed) || !a409Typed.DefiniteSubmitOutcome() {
		t.Fatalf("409 AgentError must be DefiniteSubmitOutcome, got: %v", a409Err)
	}

	// R6 Minor #5: StartFeishuRegistration requires expiresIn and pollInterval (0 accepted, missing rejected as AmbiguousResponseError).
	cRegMissing := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
	cRegMissing.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
		return testResponse(200, `{"code":200,"msg":"ok","data":{"sessionId":"freg_1","verificationUrl":"https://open.feishu.cn/qr/1"}}`), nil
	})
	_, regMissingErr := cRegMissing.StartFeishuRegistration(ctx, FeishuRegistrationStartRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", Mode: FeishuRegistrationModeCreate,
	})
	var regAmbig *AmbiguousResponseError
	if regMissingErr == nil || !errors.As(regMissingErr, &regAmbig) {
		t.Fatalf("missing expiresIn/pollInterval expected AmbiguousResponseError, got: %v", regMissingErr)
	}
	cRegZero := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
	cRegZero.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
		return testResponse(200, `{"code":200,"msg":"ok","data":{"sessionId":"freg_0","verificationUrl":"https://open.feishu.cn/qr/0","expiresIn":0,"pollInterval":0}}`), nil
	})
	regZero, regZeroErr := cRegZero.StartFeishuRegistration(ctx, FeishuRegistrationStartRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", Mode: FeishuRegistrationModeCreate,
	})
	if regZeroErr != nil || regZero.ExpiresIn != 0 || regZero.PollInterval != 0 {
		t.Fatalf("explicit zero expiresIn/pollInterval should succeed, got res=%+v err=%v", regZero, regZeroErr)
	}
	// R7 Minor #2: negative expiresIn / pollInterval rejected as AmbiguousResponseError.
	for _, negBody := range []string{
		`{"code":200,"msg":"ok","data":{"sessionId":"freg_n1","verificationUrl":"https://open.feishu.cn/qr/1","expiresIn":-1,"pollInterval":3}}`,
		`{"code":200,"msg":"ok","data":{"sessionId":"freg_n2","verificationUrl":"https://open.feishu.cn/qr/1","expiresIn":300,"pollInterval":-1}}`,
	} {
		cRegNeg := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
		cRegNeg.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
			return testResponse(200, negBody), nil
		})
		_, regNegErr := cRegNeg.StartFeishuRegistration(ctx, FeishuRegistrationStartRequest{
			AppKey: "demo_beta_", AgentKey: "bot1", Mode: FeishuRegistrationModeCreate,
		})
		var regNegAmbig *AmbiguousResponseError
		if regNegErr == nil || !errors.As(regNegErr, &regNegAmbig) {
			t.Fatalf("negative timing body %s expected AmbiguousResponseError, got: %v", negBody, regNegErr)
		}
	}

	// R7 Major #1: httptrace dispatch tracking wraps post-dispatch transport errors (e.g. http2: frame too large)
	// in AmbiguousResponseError while pre-dispatch errors (before WroteHeaders) remain non-ambiguous.
	cDispatched := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
	cDispatched.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
		if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.WroteHeaders != nil {
			tr.WroteHeaders()
		}
		return nil, errors.New("http2: frame too large")
	})
	_, dispatchedErr := cDispatched.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "sec-dispatched",
	})
	var dispatchedAmbig *AmbiguousResponseError
	if dispatchedErr == nil || !errors.As(dispatchedErr, &dispatchedAmbig) {
		t.Fatalf("post-WroteHeaders transport error expected AmbiguousResponseError, got: %v", dispatchedErr)
	}
	cPreDispatch := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
	cPreDispatch.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp 127.0.0.1:443: connect: connection refused")
	})
	_, preDispatchErr := cPreDispatch.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "sec-predispatch",
	})
	var preDispatchAmbig *AmbiguousResponseError
	if preDispatchErr == nil || errors.As(preDispatchErr, &preDispatchAmbig) {
		t.Fatalf("pre-dispatch dial error must NOT wrap AmbiguousResponseError, got: %v", preDispatchErr)
	}

	// R8 Major #1: Gateway HTTP 502/504 (HTML, empty body, or gateway JSON) on Agent & Vault MUST wrap
	// AmbiguousResponseError (preserved across secret redaction with zero leak), while 401/403/409 remain definite.
	gwCanary := "gw-504-secret-canary-888"
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"HTTP 504 HTML", 504, `<html><body>504 Gateway Timeout ` + gwCanary + `</body></html>`},
		{"HTTP 502 empty", 502, ``},
		{"HTTP 504 gateway JSON", 504, `{"code":504,"msg":"gateway timeout ` + gwCanary + `"}`},
		{"HTTP 504 strict envelope", 504, `{"code":504,"msg":"gateway timeout ` + gwCanary + `","data":{"reason":"gateway_timeout"}}`},
		{"HTTP 502 JSON with 500 code", 502, `{"code":500,"msg":"bad gateway ` + gwCanary + `"}`},
	} {
		t.Run("Agent_"+tc.name, func(t *testing.T) {
			cGW := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
			cGW.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
				return testResponse(tc.status, tc.body), nil
			})
			_, gwErr := cGW.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
				AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: gwCanary,
			})
			var gwAmbig *AmbiguousResponseError
			if gwErr == nil || !errors.As(gwErr, &gwAmbig) || gwAmbig.HTTPStatus != tc.status {
				t.Fatalf("Agent %s expected AmbiguousResponseError(HTTPStatus=%d), got: %v", tc.name, tc.status, gwErr)
			}
			if strings.Contains(gwErr.Error(), gwCanary) {
				t.Fatalf("Agent %s leaked secret canary: %v", tc.name, gwErr)
			}
		})
		t.Run("Vault_"+tc.name, func(t *testing.T) {
			cGW := New("https://example.invalid/api/make", "tok")
			cGW.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
				return testResponse(tc.status, tc.body), nil
			})
			vSec := gwCanary
			_, gwErr := cGW.CreateVaultCredential(ctx, VaultCreateRequest{
				VaultScope: VaultScope{AppID: "1", AppKey: "shop_beta_", AppRole: RoleBeta},
				Category:   VaultCategoryShared, ReferenceName: "G", Target: "https://git.qtech.cn", Kind: VaultKindSecret,
				Credential: &VaultCredentialInput{Value: &vSec},
			})
			var gwAmbig *AmbiguousResponseError
			if gwErr == nil || !errors.As(gwErr, &gwAmbig) || gwAmbig.HTTPStatus != tc.status {
				t.Fatalf("Vault %s expected AmbiguousResponseError(HTTPStatus=%d), got: %v", tc.name, tc.status, gwErr)
			}
			if strings.Contains(gwErr.Error(), gwCanary) {
				t.Fatalf("Vault %s leaked secret canary: %v", tc.name, gwErr)
			}
		})
	}

	// R10 M-01: Gateway 502/504 with authFailedCode (990300403) MUST remain AmbiguousResponseError (not swallowed by auth probe),
	// and Vault HTTP 401/403/404/409 JSON without "code" MUST remain definite *VaultError (not AmbiguousResponseError).
	for _, gwStatus := range []int{502, 504} {
		cGWAuth := New("https://example.invalid/api/make", "tok")
		cGWAuth.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
			return testResponse(gwStatus, `{"code":990300403,"msg":"gateway `+gwCanary+`"}`), nil
		})
		vSec := gwCanary
		_, err := cGWAuth.CreateVaultCredential(ctx, VaultCreateRequest{
			VaultScope: VaultScope{AppID: "1", AppKey: "shop_beta_", AppRole: RoleBeta},
			Category:   VaultCategoryShared, ReferenceName: "GAuth", Target: "https://git.qtech.cn", Kind: VaultKindSecret,
			Credential: &VaultCredentialInput{Value: &vSec},
		})
		var ambig *AmbiguousResponseError
		if err == nil || !errors.As(err, &ambig) || ambig.HTTPStatus != gwStatus || errors.Is(err, ErrAuthFailed) {
			t.Fatalf("Vault HTTP %d + 990300403 expected AmbiguousResponseError(HTTPStatus=%d) without ErrAuthFailed, got: %v", gwStatus, gwStatus, err)
		}
		if strings.Contains(err.Error(), gwCanary) {
			t.Fatalf("Vault HTTP %d + 990300403 leaked secret canary: %v", gwStatus, err)
		}
	}
	for _, tc := range []struct {
		status int
		body   string
		wantIs error
	}{
		{401, `{}`, ErrAuthFailed},
		{403, `{"msg":"forbidden without code"}`, nil},
		{404, `{}`, ErrNotFound},
		{409, `{"msg":"conflict without code"}`, nil},
	} {
		cNoCode := New("https://example.invalid/api/make", "tok")
		cNoCode.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
			return testResponse(tc.status, tc.body), nil
		})
		vSec := "vault-secret-nocode"
		_, err := cNoCode.CreateVaultCredential(ctx, VaultCreateRequest{
			VaultScope: VaultScope{AppID: "1", AppKey: "shop_beta_", AppRole: RoleBeta},
			Category:   VaultCategoryShared, ReferenceName: "NoCode", Target: "https://git.qtech.cn", Kind: VaultKindSecret,
			Credential: &VaultCredentialInput{Value: &vSec},
		})
		var ambig *AmbiguousResponseError
		var ve *VaultError
		if err == nil || errors.As(err, &ambig) || !errors.As(err, &ve) || ve.HTTPStatus != tc.status || ve.Code != 0 || !ve.DefiniteSubmitOutcome() {
			t.Fatalf("Vault HTTP %d missing code expected definite VaultError(HTTPStatus=%d, Code=0), got: %v", tc.status, tc.status, err)
		}
		if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
			t.Fatalf("Vault HTTP %d missing code expected errors.Is(%v), got: %v", tc.status, tc.wantIs, err)
		}
	}
	// Body read failure after receiving HTTP 504 headers MUST preserve HTTPStatus=504 on AmbiguousResponseError.
	cBodyErr := New("https://example.invalid/api/make", "tok")
	cBodyErr.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 504,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)),
		}, nil
	})
	vSecBody := "vault-body-err"
	_, bodyErr := cBodyErr.CreateVaultCredential(ctx, VaultCreateRequest{
		VaultScope: VaultScope{AppID: "1", AppKey: "shop_beta_", AppRole: RoleBeta},
		Category:   VaultCategoryShared, ReferenceName: "BodyErr", Target: "https://git.qtech.cn", Kind: VaultKindSecret,
		Credential: &VaultCredentialInput{Value: &vSecBody},
	})
	var bodyAmbig *AmbiguousResponseError
	if bodyErr == nil || !errors.As(bodyErr, &bodyAmbig) || bodyAmbig.HTTPStatus != 504 {
		t.Fatalf("Vault body read error after HTTP 504 expected AmbiguousResponseError(HTTPStatus=504), got: %v", bodyErr)
	}
	for _, tc := range []struct {
		status int
		body   string
	}{
		{401, `{"code":401,"msg":"unauthorized","data":{"reason":"unauthorized"}}`},
		{403, `{"code":403,"msg":"forbidden","data":{"reason":"forbidden"}}`},
		{409, `{"code":409,"msg":"conflict","data":{"reason":"version_conflict"}}`},
	} {
		cDef := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
		cDef.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
			return testResponse(tc.status, tc.body), nil
		})
		_, defErr := cDef.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
			AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "sec",
		})
		var defAmbig *AmbiguousResponseError
		if defErr == nil || errors.As(defErr, &defAmbig) {
			t.Fatalf("HTTP %d definite rejection must NOT wrap AmbiguousResponseError, got: %v", tc.status, defErr)
		}
	}

	// R8 Minor #2 & R9 Minor #2: PollFeishuRegistration rejects negative and explicit null pollInterval / precheckMismatchCount while accepting omitted or 0.
	for _, badPoll := range []string{
		`{"code":200,"msg":"ok","data":{"status":"waiting","pollInterval":-1}}`,
		`{"code":200,"msg":"ok","data":{"status":"waiting","precheckMismatchCount":-1}}`,
		`{"code":200,"msg":"ok","data":{"status":"waiting","pollInterval":null}}`,
		`{"code":200,"msg":"ok","data":{"status":"waiting","precheckMismatchCount":null}}`,
	} {
		cPollBad := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
		cPollBad.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
			return testResponse(200, badPoll), nil
		})
		if _, err := cPollBad.PollFeishuRegistration(ctx, FeishuRegistrationPollRequest{
			AppKey: "demo_beta_", AgentKey: "bot1", SessionID: "freg_1",
		}); err == nil {
			t.Fatalf("expected invalid poll field rejected for %s", badPoll)
		}
	}
	for _, okPoll := range []string{
		`{"code":200,"msg":"ok","data":{"status":"waiting"}}`,
		`{"code":200,"msg":"ok","data":{"status":"waiting","pollInterval":0,"precheckMismatchCount":0}}`,
	} {
		cPollOK := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
		cPollOK.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
			return testResponse(200, okPoll), nil
		})
		if res, err := cPollOK.PollFeishuRegistration(ctx, FeishuRegistrationPollRequest{
			AppKey: "demo_beta_", AgentKey: "bot1", SessionID: "freg_1",
		}); err != nil || res.Status != "waiting" {
			t.Fatalf("valid poll payload %s should succeed, got res=%+v err=%v", okPoll, res, err)
		}
	}

	// R10 m-04: PollFeishuRegistration MUST preserve CanAutoSyncConfig across true, false, and omitted.
	trueVal, falseVal := true, false
	for _, tc := range []struct {
		name string
		body string
		want *bool
	}{
		{"true", `{"code":200,"msg":"ok","data":{"status":"completed","appId":"cli_1","canAutoSyncConfig":true}}`, &trueVal},
		{"false", `{"code":200,"msg":"ok","data":{"status":"completed","appId":"cli_1","canAutoSyncConfig":false}}`, &falseVal},
		{"omitted", `{"code":200,"msg":"ok","data":{"status":"completed","appId":"cli_1"}}`, nil},
	} {
		cAuto := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta))
		cAuto.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
			return testResponse(200, tc.body), nil
		})
		res, err := cAuto.PollFeishuRegistration(ctx, FeishuRegistrationPollRequest{
			AppKey: "demo_beta_", AgentKey: "bot1", SessionID: "freg_auto",
		})
		if err != nil {
			t.Fatalf("canAutoSyncConfig=%s failed: %v", tc.name, err)
		}
		if tc.want == nil {
			if res.CanAutoSyncConfig != nil {
				t.Fatalf("canAutoSyncConfig omitted expected nil, got %v", *res.CanAutoSyncConfig)
			}
		} else if res.CanAutoSyncConfig == nil || *res.CanAutoSyncConfig != *tc.want {
			t.Fatalf("canAutoSyncConfig=%s expected %v, got %v", tc.name, *tc.want, res.CanAutoSyncConfig)
		}
	}

	// R9 Minor #1: Redacting secret words matching TLS/HTTP2 pre-send error text (e.g. username="client", password="handshake")
	// MUST preserve PreSendError (DefiniteSubmitOutcome() == true) and NOT wrap AmbiguousResponseError.
	for _, tc := range []struct {
		name      string
		user      string
		pass      string
		transport error
	}{
		{"redacted client in http2 pre-send", "client", "pw-1", errors.New("http2: client conn could not be established")},
		{"redacted handshake in TLS timeout", "u-1", "handshake", errors.New("net/http: TLS handshake timeout")},
		{"redacted peer in http2 header limit", "peer", "pw-2", errors.New("http2: request header list larger than peer's advertised limit")},
	} {
		cPre := New("https://example.invalid/api/make", "tok")
		cPre.httpClient.Transport = agentTransport(func(_ *http.Request) (*http.Response, error) {
			return nil, tc.transport
		})
		u, p := tc.user, tc.pass
		_, preErr := cPre.CreateVaultCredential(ctx, VaultCreateRequest{
			VaultScope: VaultScope{AppID: "1", AppKey: "shop_beta_", AppRole: RoleBeta},
			Category:   VaultCategoryShared, ReferenceName: "Pre", Target: "https://git.qtech.cn", Kind: VaultKindAccountPassword,
			Credential: &VaultCredentialInput{Username: &u, Password: &p},
		})
		var preTyped *PreSendError
		var ambigTyped *AmbiguousResponseError
		if preErr == nil || !errors.As(preErr, &preTyped) || !preTyped.DefiniteSubmitOutcome() || errors.As(preErr, &ambigTyped) {
			t.Fatalf("%s: expected PreSendError (DefiniteSubmitOutcome) preserved through redaction, got: %v", tc.name, preErr)
		}
	}
}

// TestFeishuContractSchemas validates all 4 Feishu registration/sync/credential requests and responses
// against the offline OpenAPI snapshot (testdata/console.feishu.openapi.json).
// Note: these endpoints currently declare x-make-audience: console in backend OpenAPI pending formal CLI audience alignment.
func TestFeishuContractSchemas(t *testing.T) {
	raw, err := os.ReadFile("testdata/console.feishu.openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	contract := &publicContract{compiler: jsonschema.NewCompiler()}
	if err := json.Unmarshal(raw, contract); err != nil {
		t.Fatal(err)
	}
	if err := contract.compiler.AddResource("mem:///api.json", doc); err != nil {
		t.Fatal(err)
	}

	c := New("https://example.invalid/api/make", "tok", WithAppRole(RoleBeta), WithDryRun(true))
	seen := map[string]bool{}
	pollCount := 0
	c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(r.URL.Path, "/api/make/agent/v1")
		action := r.Header.Get("X-Make-Target")
		target, ok := contract.Paths[path].Post.Targets[action]
		if !ok {
			t.Fatalf("unknown feishu contract action %s %s", path, action)
		}
		seen[path+action] = true
		reqBytes, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := contract.validate(t, target.Request.Ref, reqBytes); err != nil {
			t.Fatalf("%s %s request invalid: %v\nbody=%s", path, action, err, string(reqBytes))
		}
		var data string
		switch path + "|" + action {
		case "/feishu-registration|MakeService.CreateResource":
			data = `{"sessionId":"freg_1","verificationUrl":"https://open.feishu.cn/qr/1","qrVerificationUrl":"https://make.example.com/precheck/1","precheckEnabled":true,"expectedOrgName":"测试企业","userCode":"CODE-1","expiresIn":300,"pollInterval":3}`
		case "/feishu-registration|MakeService.StatusResource":
			pollCount++
			if pollCount == 1 {
				data = `{"status":"waiting","pollInterval":3,"expectedOrgName":"测试企业","precheckStatus":"mismatch","precheckMismatchOrg":"其他企业","precheckMismatchCount":2}`
			} else {
				data = `{"status":"completed","appId":"cli_done_1","feishuPublishState":"pending_approval","unauditVersionId":"ver_2","canAutoSyncConfig":true,"steps":[{"key":"publish","label":"提交发布","status":"done"}],"message":"等待飞书管理员审批"}`
			}
		case "/feishu-registration/provision|MakeService.CreateResource":
			data = `{"feishuPublishState":"pending_approval","unauditVersionId":"ver_1","canAutoSyncConfig":true,"steps":[{"key":"publish","label":"提交发布","status":"done"}],"message":"等待飞书管理员审批"}`
		case "/feishu-registration/credential|MakeService.UpdateResource":
			data = `{"syncedToFeishu":true,"feishuPublishState":"published"}`
		}
		body := `{"code":200,"msg":"ok","data":` + data + `}`
		if err := contract.validate(t, target.Response.Ref, []byte(body)); err != nil {
			t.Fatalf("%s %s response invalid: %v\nbody=%s", path, action, err, body)
		}
		return testResponse(200, body), nil
	})

	ctx := context.Background()
	recvAll := true
	if _, err := c.StartFeishuRegistration(ctx, FeishuRegistrationStartRequest{
		AppKey:                  "shop_beta_",
		AgentKey:                "assistant",
		Mode:                    FeishuRegistrationModeCreate,
		BotName:                 "客服助手",
		BotDesc:                 "处理客户咨询",
		InvocationMode:          "message_requester",
		AvailabilityScope:       &ChannelAvailabilityScope{Mode: "partial", MemberIDs: []string{"1001"}, DepartmentIDs: []string{"0"}, IncludeSubdepartments: true},
		ReceiveAllGroupMessages: &recvAll,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.StartFeishuRegistration(ctx, FeishuRegistrationStartRequest{
		AppKey:      "shop_beta_",
		AgentKey:    "assistant",
		Mode:        FeishuRegistrationModeUpgradeScopes,
		TargetAppID: "cli_existing_123",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PollFeishuRegistration(ctx, FeishuRegistrationPollRequest{
		AppKey: "shop_beta_", AgentKey: "assistant", SessionID: "freg_1",
	}); err != nil {
		t.Fatal(err)
	}
	donePoll, err := c.PollFeishuRegistration(ctx, FeishuRegistrationPollRequest{
		AppKey: "shop_beta_", AgentKey: "assistant", SessionID: "freg_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if donePoll.Status != FeishuRegistrationStatusCompleted || donePoll.AppID != "cli_done_1" || donePoll.CanAutoSyncConfig == nil || !*donePoll.CanAutoSyncConfig {
		t.Fatalf("completed poll decoded fields mismatch: %+v", donePoll)
	}
	if _, err := c.SyncFeishuProvision(ctx, FeishuProvisionSyncRequest{
		AppKey: "shop_beta_", AgentKey: "assistant", BindingID: "binding_1",
	}); err != nil {
		t.Fatal(err)
	}
	syncTrue := true
	if _, err := c.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "shop_beta_", AgentKey: "assistant", BindingID: "binding_1",
		AppSecret: "sec", EncryptKey: "enc", VerificationToken: "vt", SyncToFeishu: &syncTrue,
	}); err != nil {
		t.Fatal(err)
	}

	// Ensure every single path+target in the snapshot was covered.
	for path, item := range contract.Paths {
		for verb := range item.Post.Targets {
			if !seen[path+verb] {
				t.Errorf("uncovered feishu contract target %s %s", path, verb)
			}
		}
	}

	// Negative schema checks: botName > 120, appSecret > 512, unknown property rejected.
	startRef := contract.Paths["/feishu-registration"].Post.Targets["MakeService.CreateResource"].Request.Ref
	if contract.validate(t, startRef, []byte(`{"appKey":"shop","agentKey":"a","mode":"create","botName":"`+strings.Repeat("x", 121)+`"}`)) == nil {
		t.Errorf("expected schema rejection for botName > 120 chars")
	}
	if contract.validate(t, startRef, []byte(`{"appKey":"shop","agentKey":"a","mode":"create","unknownField":1}`)) == nil {
		t.Errorf("expected schema rejection for unknown field")
	}
	credRef := contract.Paths["/feishu-registration/credential"].Post.Targets["MakeService.UpdateResource"].Request.Ref
	if contract.validate(t, credRef, []byte(`{"appKey":"shop","agentKey":"a","appSecret":"`+strings.Repeat("s", 513)+`"}`)) == nil {
		t.Errorf("expected schema rejection for appSecret > 512 chars")
	}
}
