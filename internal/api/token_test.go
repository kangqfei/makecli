// [INPUT]: token.go 的 ParseJWTTimeClaims / CheckTokenExpired 与 Client（UpdateAgent / ListApps / OCR）
// [OUTPUT]: 验证 JWT 时间声明解析、RFC 7519 过期边界（now >= exp）、无 exp/非 JWT 放行、发包前拦截（零 HTTP 请求 + PreSendError）及同客户端跨调用自然到期拦截。
// [POS]: internal/api 令牌本地过期守卫的单元测试。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(body) + "." + enc([]byte("sig"))
}

func stubTokenNow(t *testing.T, now time.Time) {
	t.Helper()
	orig := tokenNow
	tokenNow = func() time.Time { return now }
	t.Cleanup(func() { tokenNow = orig })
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

	t.Run("fractional exp numeric date", func(t *testing.T) {
		tok := makeTestJWT(t, map[string]any{"exp": float64(base.Unix()) + 0.5})
		if err := CheckTokenExpired(tok, base); err != nil {
			t.Fatalf("expected valid before fractional exp, got: %v", err)
		}
		if err := CheckTokenExpired(tok, base.Add(time.Second)); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected expired after fractional exp, got: %v", err)
		}
	})

	t.Run("non-JWT, no-exp PAT, and overflow exp fall through", func(t *testing.T) {
		for _, tok := range []string{
			"opaque-token",
			makeTestJWT(t, map[string]any{"sub": "pat-never-expires"}),
			makeTestJWT(t, map[string]any{"exp": 0}),
			makeTestJWT(t, map[string]any{"exp": -10}),
			makeTestJWT(t, map[string]any{"exp": 1e30}),
		} {
			if err := CheckTokenExpired(tok, base); err != nil {
				t.Fatalf("token %q should fall through to server, got: %v", tok, err)
			}
		}
	})
}

func TestClientBlocksExpiredJWTBeforeDispatch(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	stubTokenNow(t, base)

	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":{}}`))
	}))
	defer srv.Close()

	expiredJWT := makeTestJWT(t, map[string]any{
		"iat": base.Add(-2 * time.Hour).Unix(),
		"exp": base.Add(-time.Minute).Unix(),
	})
	c := New(srv.URL+"/api/make", expiredJWT)

	desc := "SESSION88"
	if _, err := c.UpdateAgent(UpdateAgentRequest{AppKey: "shop_beta_", Key: "demo", Description: &desc}); err == nil {
		t.Fatal("UpdateAgent succeeded with expired JWT")
	} else {
		var preSend *PreSendError
		if !errors.Is(err, ErrAuthFailed) || !errors.As(err, &preSend) || !preSend.DefiniteSubmitOutcome() {
			t.Fatalf("expected PreSendError wrapping ErrAuthFailed, got: %T %v", err, err)
		}
	}

	if _, _, err := c.ListApps(1, 10, ""); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("ListApps expected ErrAuthFailed, got: %v", err)
	}

	if _, err := c.OCR("invoice.png", strings.NewReader("png"), OCROptions{}); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("OCR expected ErrAuthFailed, got: %v", err)
	}

	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests for expired JWT, got %d", hits)
	}
}

func TestClientBlocksMidFlightNaturalExpiryOnSameClient(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	orig := tokenNow
	tokenNow = func() time.Time { return now }
	t.Cleanup(func() { tokenNow = orig })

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
	c := New(srv.URL+"/api/make", shortJWT)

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
