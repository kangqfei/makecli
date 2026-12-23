// [INPUT]: token.go 的 InspectJWTTimeClaims / ParseJWTTimeClaims / CheckTokenExpired 与 Client（WithClock / UpdateAgent / GetApp / ListApps / OCR / BulkCreateRecords）
// [OUTPUT]: 验证 JWT 时间声明独立解析（畸形 iat 不影响过期 exp、显式 exp<=0 与畸形 exp 均 fail-closed、大小写/空白/填充/小数边界矩阵、无 exp PAT 与不透明令牌放行）、客户端实例级时钟、普通 Meta/OCR 401 识别与凭证脱敏、Agent 502+401 不误判鉴权及 BulkCreateRecords 发包前过期不误报结果未知。
// [POS]: internal/api 令牌本地过期守卫与横切 401 语义的单元测试。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return makeTestJWTRawPayload(body)
}

func makeTestJWTRawPayload(payload []byte) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(payload) + "." + enc([]byte("sig"))
}

func makePaddedTestJWT(payload []byte) string {
	enc := base64.URLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(payload) + "." + enc([]byte("sig"))
}

func TestParseJWTTimeClaimsAndCheckTokenExpired(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	t.Run("valid integer iat and exp", func(t *testing.T) {
		tok := makeTestJWT(t, map[string]any{
			"iat": base.Add(-time.Hour).Unix(),
			"exp": base.Add(time.Hour).Unix(),
		})
		iat, exp, err := ParseJWTTimeClaims(tok)
		if err != nil {
			t.Fatalf("ParseJWTTimeClaims: %v", err)
		}
		if !iat.Equal(base.Add(-time.Hour)) || !exp.Equal(base.Add(time.Hour)) {
			t.Fatalf("got iat=%v exp=%v", iat, exp)
		}
		if err := CheckTokenExpired(tok, base); err != nil {
			t.Fatalf("valid token rejected: %v", err)
		}
	})

	t.Run("exact boundary now == exp is expired per RFC 7519", func(t *testing.T) {
		tok := makeTestJWT(t, map[string]any{"exp": base.Unix()})
		err := CheckTokenExpired(tok, base)
		if !errors.Is(err, ErrAuthFailed) || !strings.Contains(err.Error(), "token expired at") {
			t.Fatalf("now == exp expected ErrAuthFailed, got: %v", err)
		}
	})

	t.Run("fractional exp numeric date boundaries", func(t *testing.T) {
		tok := makeTestJWT(t, map[string]any{"exp": float64(base.Unix()) + 0.5})
		if err := CheckTokenExpired(tok, base); err != nil {
			t.Fatalf("expected valid before fractional exp, got: %v", err)
		}
		if err := CheckTokenExpired(tok, base.Add(499*time.Millisecond)); err != nil {
			t.Fatalf("expected valid 1ms before fractional exp, got: %v", err)
		}
		if err := CheckTokenExpired(tok, base.Add(500*time.Millisecond)); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected expired at exact fractional exp, got: %v", err)
		}
		if err := CheckTokenExpired(tok, base.Add(time.Second)); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected expired after fractional exp, got: %v", err)
		}

		// 十进制 .2（float64 无法精确表示）必须精确到纳秒，不因 float64 舍入放过 exact now == exp。
		dec2Tok := makeTestJWTRawPayload([]byte(`{"exp":` + jsonInt(base.Unix()) + `.2}`))
		if err := CheckTokenExpired(dec2Tok, base.Add(199999999*time.Nanosecond)); err != nil {
			t.Fatalf("expected valid 1ns before .2 exp, got: %v", err)
		}
		if err := CheckTokenExpired(dec2Tok, base.Add(200*time.Millisecond)); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected expired at exact .2 exp boundary, got: %v", err)
		}

		// 负十进制小数 -0.2 与极大指数防 DoS 边界。
		negDecTok := makeTestJWTRawPayload([]byte(`{"exp":-0.2}`))
		if err := CheckTokenExpired(negDecTok, base); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected negative fractional exp -0.2 to be expired, got: %v", err)
		}
		hugeExpTok := makeTestJWTRawPayload([]byte(`{"exp":1e99999999}`))
		if err := CheckTokenExpired(hugeExpTok, base); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected huge exponent exp to fail closed, got: %v", err)
		}
	})

	t.Run("malformed iat never hides valid expired exp", func(t *testing.T) {
		expSec := base.Add(-time.Minute).Unix()
		rawPayloads := []string{
			`{"iat":"bad-string","exp":` + jsonInt(expSec) + `}`,
			`{"iat":[1,2,3],"exp":` + jsonInt(expSec) + `}`,
			`{"iat":{"nested":true},"exp":` + jsonInt(expSec) + `}`,
			`{"iat":1e309,"exp":` + jsonInt(expSec) + `}`,
			`{"iat":null,"exp":` + jsonInt(expSec) + `}`,
		}
		for _, raw := range rawPayloads {
			tok := makeTestJWTRawPayload([]byte(raw))
			iat, exp, err := ParseJWTTimeClaims(tok)
			if err != nil {
				t.Fatalf("payload %s: ParseJWTTimeClaims unexpected error: %v", raw, err)
			}
			if !iat.IsZero() {
				t.Fatalf("payload %s: malformed iat must be ignored, got %v", raw, iat)
			}
			if !exp.Equal(time.Unix(expSec, 0)) {
				t.Fatalf("payload %s: got exp=%v, want %v", raw, exp, time.Unix(expSec, 0))
			}
			if err := CheckTokenExpired(tok, base); !errors.Is(err, ErrAuthFailed) {
				t.Fatalf("payload %s: expected ErrAuthFailed, got %v", raw, err)
			}
		}
	})

	t.Run("explicit exp <= 0 is treated as expired, never no-exp", func(t *testing.T) {
		for _, raw := range []string{
			`{"exp":0}`,
			`{"exp":0.0}`,
			`{"exp":-1}`,
			`{"exp":-10}`,
			`{"exp":-0.5}`,
		} {
			tok := makeTestJWTRawPayload([]byte(raw))
			claims, ok := InspectJWTTimeClaims(tok)
			if !ok || !claims.HasExp || claims.ExpMalformed {
				t.Fatalf("payload %s: unexpected claims %+v ok=%v", raw, claims, ok)
			}
			err := CheckTokenExpired(tok, base)
			if !errors.Is(err, ErrAuthFailed) || !strings.Contains(err.Error(), "token expired at") {
				t.Fatalf("payload %s: expected expired ErrAuthFailed, got: %v", raw, err)
			}
		}
	})

	t.Run("explicit malformed or duplicate exp fails closed", func(t *testing.T) {
		for _, raw := range []string{
			`{"exp":"soon"}`,
			`{"exp":[]}`,
			`{"exp":{}}`,
			`{"exp":null}`,
			`{"exp":true}`,
			`{"exp":1e30}`,
			`{"exp":-1e30}`,
			`{"exp":1e309}`,
			`{"exp":1700000000,"exp":4102444800}`,
		} {
			tok := makeTestJWTRawPayload([]byte(raw))
			claims, ok := InspectJWTTimeClaims(tok)
			if !ok || !claims.HasExp || !claims.ExpMalformed {
				t.Fatalf("payload %s: expected HasExp=true ExpMalformed=true, got %+v ok=%v", raw, claims, ok)
			}
			if _, _, err := ParseJWTTimeClaims(tok); err == nil {
				t.Fatalf("payload %s: ParseJWTTimeClaims expected error", raw)
			}
			if err := CheckTokenExpired(tok, base); !errors.Is(err, ErrAuthFailed) {
				t.Fatalf("payload %s: CheckTokenExpired expected ErrAuthFailed, got: %v", raw, err)
			}
		}
	})

	t.Run("case sensitivity, whitespace, and base64url padding matrix", func(t *testing.T) {
		// 大写 EXP 不按小写 exp 识别（避免忽略大小写误匹配）
		upperOnly := makeTestJWTRawPayload([]byte(`{"EXP":1,"sub":"pat"}`))
		if err := CheckTokenExpired(upperOnly, base); err != nil {
			t.Fatalf("uppercase EXP without lowercase exp should not trigger expiry: %v", err)
		}
		// 同时存在大写 EXP 与小写已过期 exp 时仍按小写 exp 拦截
		mixedCase := makeTestJWTRawPayload([]byte(`{"EXP":4102444800,"exp":1}`))
		if err := CheckTokenExpired(mixedCase, base); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("mixed EXP + expired exp expected ErrAuthFailed, got: %v", err)
		}
		// 带外层空白或 base64url '=' 填充的过期 JWT 仍本地拦截（fail-closed）
		expiredPayload := []byte(`{"exp":` + jsonInt(base.Add(-time.Minute).Unix()) + `}`)
		if err := CheckTokenExpired("  "+makeTestJWTRawPayload(expiredPayload)+" \t", base); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("outer-whitespace expired JWT expected ErrAuthFailed, got: %v", err)
		}
		if err := CheckTokenExpired(makePaddedTestJWT(expiredPayload), base); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("padded expired JWT expected ErrAuthFailed, got: %v", err)
		}
	})

	t.Run("opaque non-JWT and missing-exp PAT fall through to server", func(t *testing.T) {
		for _, tok := range []string{
			"opaque-token",
			"pat.v1.secret",
			makeTestJWT(t, map[string]any{"sub": "pat-never-expires"}),
			makeTestJWT(t, map[string]any{"iat": base.Add(-time.Hour).Unix(), "sub": "pat-with-iat-no-exp"}),
		} {
			if err := CheckTokenExpired(tok, base); err != nil {
				t.Fatalf("token %q should fall through to server, got: %v", tok, err)
			}
		}
	})
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestClientBlocksExpiredAndMalformedExpJWTBeforeDispatch(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":{}}`))
	}))
	defer srv.Close()

	blockedTokens := []struct {
		name string
		tok  string
	}{
		{"normal expired", makeTestJWT(t, map[string]any{"iat": base.Add(-2 * time.Hour).Unix(), "exp": base.Add(-time.Minute).Unix()})},
		{"malformed iat + expired exp", makeTestJWTRawPayload([]byte(`{"iat":"broken","exp":` + jsonInt(base.Add(-time.Minute).Unix()) + `}`))},
		{"overflow iat + expired exp", makeTestJWTRawPayload([]byte(`{"iat":1e309,"exp":` + jsonInt(base.Add(-time.Minute).Unix()) + `}`))},
		{"explicit exp=0", makeTestJWTRawPayload([]byte(`{"exp":0}`))},
		{"explicit negative exp", makeTestJWTRawPayload([]byte(`{"exp":-10}`))},
		{"malformed string exp", makeTestJWTRawPayload([]byte(`{"exp":"soon"}`))},
	}

	for _, tc := range blockedTokens {
		t.Run(tc.name, func(t *testing.T) {
			c := New(srv.URL+"/api/make", tc.tok, WithClock(func() time.Time { return base }))

			desc := "SESSION88"
			_, err := c.UpdateAgent(UpdateAgentRequest{AppKey: "shop_beta_", Key: "demo", Description: &desc})
			var preSend *PreSendError
			if !errors.Is(err, ErrAuthFailed) || !errors.As(err, &preSend) || !preSend.DefiniteSubmitOutcome() {
				t.Fatalf("UpdateAgent expected PreSendError wrapping ErrAuthFailed, got: %T %v", err, err)
			}
			if _, _, err := c.ListApps(1, 10, ""); !errors.Is(err, ErrAuthFailed) {
				t.Fatalf("ListApps expected ErrAuthFailed, got: %v", err)
			}
			if _, err := c.OCR("invoice.png", strings.NewReader("png"), OCROptions{}); !errors.Is(err, ErrAuthFailed) {
				t.Fatalf("OCR expected ErrAuthFailed, got: %v", err)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for blocked JWTs, got %d", hits.Load())
	}
}

func TestClientBlocksMidFlightNaturalExpiryOnSameClient(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":{"key":"shop_beta_","name":"Shop","meta":{"appRole":"beta"}}}`))
	}))
	defer srv.Close()

	shortJWT := makeTestJWT(t, map[string]any{
		"iat": now.Unix(),
		"exp": now.Add(3 * time.Second).Unix(),
	})
	c := New(srv.URL+"/api/make", shortJWT, WithClock(func() time.Time { return now }))

	if _, err := c.GetApp("shop_beta_"); err != nil {
		t.Fatalf("GetApp before expiry failed: %v", err)
	}
	// 同一 Client 跨过自然过期时刻后，后续写请求必须发包前终止。
	now = now.Add(4 * time.Second)

	desc := "SESSION88"
	_, err := c.UpdateAgent(UpdateAgentRequest{AppKey: "shop_beta_", Key: "demo", Description: &desc})
	var preSend *PreSendError
	if !errors.Is(err, ErrAuthFailed) || !errors.As(err, &preSend) {
		t.Fatalf("expected PreSendError wrapping ErrAuthFailed after natural expiry, got: %v", err)
	}
	if len(paths) != 1 || paths[0] != "/api/make/meta/v1/app" {
		t.Fatalf("unexpected server calls after natural expiry: %v", paths)
	}
}

func TestBulkCreateRecordsPreSendExpiryNotOutcomeUnknown(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	var roundTrips atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		roundTrips.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":{"total":1,"successCount":1,"failedCount":0,"items":[{"index":0,"code":200,"recordID":"1"}]}}`))
	}))
	defer srv.Close()

	shortJWT := makeTestJWT(t, map[string]any{"exp": now.Add(2 * time.Second).Unix()})
	c := New(srv.URL, shortJWT, WithClock(func() time.Time { return now }))

	// 构造客户端时尚未过期，发包前推进时钟使其过期。
	now = now.Add(5 * time.Second)

	_, err := c.BulkCreateRecords("crm", "order", []json.RawMessage{json.RawMessage(`{"name":"a"}`)})
	var preSend *PreSendError
	if !errors.Is(err, ErrAuthFailed) || !errors.As(err, &preSend) {
		t.Fatalf("expected PreSendError wrapping ErrAuthFailed, got: %v", err)
	}
	if errors.Is(err, ErrBulkCreateOutcomeUnknown) {
		t.Fatalf("pre-send expired JWT must NOT be classified as ErrBulkCreateOutcomeUnknown: %v", err)
	}
	if roundTrips.Load() != 0 {
		t.Fatalf("expected 0 HTTP round trips, got %d", roundTrips.Load())
	}
}

func TestMetaAndOCRHTTP401MapToErrAuthFailedAndRedactSecrets(t *testing.T) {
	secretTok := makeTestJWT(t, map[string]any{"sub": "live-user"})

	t.Run("Meta GetApp HTTP 401 variants and credential reflection redaction", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"HTTP 401 code 401", http.StatusUnauthorized, `{"code":401,"msg":"token expired"}`},
			{"HTTP 401 empty body", http.StatusUnauthorized, ``},
			{"HTTP 401 empty json", http.StatusUnauthorized, `{}`},
			{"HTTP 200 code 401", http.StatusOK, `{"code":401,"msg":"unauthorized"}`},
			{"HTTP 401 echoing bearer jwt", http.StatusUnauthorized, `{"code":401,"msg":"rejected Bearer ` + secretTok + ` password=secret-pass"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				_, err := New(srv.URL+"/api/make", secretTok).GetApp("shop_beta_")
				if !errors.Is(err, ErrAuthFailed) {
					t.Fatalf("expected ErrAuthFailed, got: %v", err)
				}
				if strings.Contains(err.Error(), secretTok) || strings.Contains(err.Error(), "secret-pass") {
					t.Fatalf("Meta 401 error leaked echoed credential: %v", err)
				}
			})
		}
	})

	t.Run("OCR HTTP 401 maps to ErrAuthFailed and redacts echoed token", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":401,"msg":"bad token ` + secretTok + `"}`))
		}))
		defer srv.Close()

		_, err := New(srv.URL+"/api/make", secretTok).OCR("inv.png", strings.NewReader("png"), OCROptions{})
		if !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("OCR HTTP 401 expected ErrAuthFailed, got: %v", err)
		}
		if strings.Contains(err.Error(), secretTok) {
			t.Fatalf("OCR 401 error leaked echoed token: %v", err)
		}
	})

	t.Run("Meta 401 with --debug redacts echoed token from debug output", func(t *testing.T) {
		for _, format := range []DebugFormat{DebugText, DebugJSON} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":401,"msg":"rejected Bearer ` + secretTok + `"}`))
			}))
			var dbg strings.Builder
			c := New(srv.URL+"/api/make", secretTok, WithDebug(true, format))
			c.debug.w = &dbg
			c.debug.color = false
			_, err := c.GetApp("shop_beta_")
			srv.Close()
			if !errors.Is(err, ErrAuthFailed) {
				t.Fatalf("format %v expected ErrAuthFailed, got: %v", format, err)
			}
			if strings.Contains(dbg.String(), secretTok) {
				t.Fatalf("format %v --debug output leaked echoed token:\n%s", format, dbg.String())
			}
		}
	})

	t.Run("Vault HTTP 401 empty body and code 401 redact token and preserve VaultError", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"empty body HTTP 401", http.StatusUnauthorized, ``},
			{"code 401 echoing token", http.StatusOK, `{"code":401,"msg":"bad Bearer ` + secretTok + `"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer srv.Close()

				_, err := New(srv.URL+"/api/make", secretTok).ListVaultCredentials(t.Context(), VaultListRequest{
					VaultScope: VaultScope{AppID: "1", AppKey: "shop_beta_", AppRole: RoleBeta},
					Category:   VaultCategoryShared,
				})
				var ve *VaultError
				if !errors.As(err, &ve) || !errors.Is(err, ErrAuthFailed) {
					t.Fatalf("expected VaultError wrapping ErrAuthFailed, got: %T %v", err, err)
				}
				if strings.Contains(ve.Message, secretTok) || strings.Contains(err.Error(), secretTok) {
					t.Fatalf("Vault 401 leaked echoed token: %+v / %v", ve, err)
				}
			})
		}
	})

	t.Run("Agent HTTP 502 with code 401 remains AmbiguousResponseError without ErrAuthFailed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"code":401,"msg":"gateway 502"}`))
		}))
		defer srv.Close()

		desc := "x"
		_, err := New(srv.URL+"/api/make", secretTok).UpdateAgent(UpdateAgentRequest{AppKey: "shop_beta_", Key: "demo", Description: &desc})
		var ambig *AmbiguousResponseError
		if !errors.As(err, &ambig) || ambig.HTTPStatus != http.StatusBadGateway {
			t.Fatalf("expected AmbiguousResponseError(502), got: %v", err)
		}
		if errors.Is(err, ErrAuthFailed) {
			t.Fatalf("HTTP 502 gateway response must NOT match ErrAuthFailed: %v", err)
		}
	})
}
