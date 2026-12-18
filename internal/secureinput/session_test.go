package secureinput

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

var csrfLineRe = regexp.MustCompile(`const csrf = "([0-9a-f]{64})";`)

func baseTestSpec() SessionSpec {
	return SessionSpec{
		Title:       "新增保险箱凭据",
		Subtitle:    "密值将直接发送至 Make 保险箱，不经过 AI 对话。",
		Environment: "dev",
		Context: []ContextItem{
			{Label: "物理应用", Value: "demo_app_beta_", Mono: true},
			{Label: "目标", Value: "https://git.qtech.cn", Mono: true},
		},
		Fields: []FieldSpec{
			{Name: "value", Label: "密钥值", Secret: true, Required: true, MaxBytes: 64},
		},
		Timeout: 5 * time.Second,
	}
}

func startTestSession(t *testing.T, ctx context.Context, spec SessionSpec, onSubmit SubmitHandler) (SessionInfo, <-chan outcome) {
	t.Helper()
	readyCh := make(chan SessionInfo, 1)
	doneCh := make(chan outcome, 1)
	go func() {
		res, err := Run(ctx, spec, func(info SessionInfo) {
			readyCh <- info
		}, onSubmit)
		doneCh <- outcome{result: res, err: err}
	}()
	select {
	case info := <-readyCh:
		return info, doneCh
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for secure input session to start")
		return SessionInfo{}, nil
	}
}

func fetchFormAndCSRF(t *testing.T, pageURL string) (string, http.Header, string) {
	t.Helper()
	resp, err := http.Get(pageURL)
	if err != nil {
		t.Fatalf("GET %s failed: %v", pageURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read page body: %v", err)
	}
	body := string(raw)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET page status=%d body=%s", resp.StatusCode, body)
	}
	m := csrfLineRe.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("missing CSRF token in rendered page")
	}
	return body, resp.Header, m[1]
}

func TestRunSecurityHeadersAndSuccessfulSubmit(t *testing.T) {
	spec := baseTestSpec()
	spec.ProdWarning = true
	spec.Context = append(spec.Context, ContextItem{Label: "XSS", Value: `<script>alert("xss")</script>`})

	var received string
	info, doneCh := startTestSession(t, context.Background(), spec, func(_ context.Context, values map[string]string) (SubmitResult, error) {
		received = values["value"]
		return SubmitResult{
			Title:   "凭据已写入",
			Summary: []ContextItem{{Label: "Connection ID", Value: "vc2_0123456789abcdef0123456789abcdef", Mono: true}},
		}, nil
	})

	if !strings.HasPrefix(info.URL, "http://127.0.0.1:") {
		t.Fatalf("unexpected non-loopback URL: %s", info.URL)
	}
	if len(info.VerificationCode) != 7 || info.VerificationCode[3] != '-' {
		t.Fatalf("unexpected verification code: %q", info.VerificationCode)
	}

	body, hdr, csrf := fetchFormAndCSRF(t, info.URL)
	// Verify strict security headers.
	csp := hdr.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "frame-ancestors 'none'", "base-uri 'none'", "connect-src 'self'", "style-src 'nonce-", "script-src 'nonce-"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP missing %q: %s", want, csp)
		}
	}
	if hdr.Get("X-Frame-Options") != "DENY" || hdr.Get("X-Content-Type-Options") != "nosniff" ||
		hdr.Get("Referrer-Policy") != "no-referrer" || !strings.Contains(hdr.Get("Cache-Control"), "no-store") {
		t.Fatalf("missing required security headers: %+v", hdr)
	}
	// Verify XSS escaping and prod warning.
	if strings.Contains(body, `<script>alert("xss")</script>`) {
		t.Fatalf("unescaped XSS found in rendered page")
	}
	if !strings.Contains(body, info.VerificationCode) || !strings.Contains(body, "生产环境") {
		t.Fatalf("missing verification code or production warning in rendered page")
	}

	u, _ := url.Parse(info.URL)
	origin := "http://" + u.Host

	// Submit with valid Origin, CSRF, and Content-Type.
	reqBody, _ := json.Marshal(map[string]any{"values": map[string]string{"value": "top-secret-token-value"}})
	req, _ := http.NewRequest(http.MethodPost, info.URL+"/submit", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-CSRF-Token", csrf)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST submit: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200 OK, got %d: %s", resp.StatusCode, string(raw))
	}

	// One-shot check: second submit must fail (410 Gone or connection closed after shutdown).
	req2, _ := http.NewRequest(http.MethodPost, info.URL+"/submit", bytes.NewReader(reqBody))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Origin", origin)
	req2.Header.Set("X-CSRF-Token", csrf)
	if resp2, err2 := http.DefaultClient.Do(req2); err2 == nil {
		_ = resp2.Body.Close()
		if resp2.StatusCode == http.StatusOK {
			t.Fatalf("one-shot violation: second submit returned 200 OK")
		}
	}

	out := <-doneCh
	if out.err != nil {
		t.Fatalf("Run returned error: %v", out.err)
	}
	if received != "top-secret-token-value" {
		t.Fatalf("handler received wrong value: %q", received)
	}
	if out.result.Title != "凭据已写入" {
		t.Fatalf("unexpected result: %+v", out.result)
	}
}

func TestRunSecurityRejections(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	info, doneCh := startTestSession(t, ctx, baseTestSpec(), func(_ context.Context, _ map[string]string) (SubmitResult, error) {
		t.Errorf("submit handler must not be called for rejected requests")
		return SubmitResult{}, nil
	})
	_, _, csrf := fetchFormAndCSRF(t, info.URL)
	u, _ := url.Parse(info.URL)
	origin := "http://" + u.Host
	payload := `{"values":{"value":"abc"}}`

	// 1. DNS rebinding: mismatched Host header -> 403.
	reqHost, _ := http.NewRequest(http.MethodGet, info.URL, nil)
	reqHost.Host = "evil.example.com:1234"
	resp, err := http.DefaultClient.Do(reqHost)
	if err != nil {
		t.Fatalf("host test request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for evil Host, got %d", resp.StatusCode)
	}

	// 2. Wrong Origin -> 403.
	reqOrig, _ := http.NewRequest(http.MethodPost, info.URL+"/submit", strings.NewReader(payload))
	reqOrig.Header.Set("Content-Type", "application/json")
	reqOrig.Header.Set("Origin", "https://evil.example.com")
	reqOrig.Header.Set("X-CSRF-Token", csrf)
	resp, _ = http.DefaultClient.Do(reqOrig)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for evil Origin, got %d", resp.StatusCode)
	}

	// 3. Cross-site Sec-Fetch-Site -> 403.
	reqFetch, _ := http.NewRequest(http.MethodPost, info.URL+"/submit", strings.NewReader(payload))
	reqFetch.Header.Set("Content-Type", "application/json")
	reqFetch.Header.Set("Origin", origin)
	reqFetch.Header.Set("Sec-Fetch-Site", "cross-site")
	reqFetch.Header.Set("X-CSRF-Token", csrf)
	resp, _ = http.DefaultClient.Do(reqFetch)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site Sec-Fetch-Site, got %d", resp.StatusCode)
	}

	// 4. Wrong Content-Type (simple HTML form) -> 415.
	reqCT, _ := http.NewRequest(http.MethodPost, info.URL+"/submit", strings.NewReader("value=abc"))
	reqCT.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqCT.Header.Set("Origin", origin)
	reqCT.Header.Set("X-CSRF-Token", csrf)
	resp, _ = http.DefaultClient.Do(reqCT)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for form content-type, got %d", resp.StatusCode)
	}

	// 5. Wrong CSRF token -> 403.
	reqCSRF, _ := http.NewRequest(http.MethodPost, info.URL+"/submit", strings.NewReader(payload))
	reqCSRF.Header.Set("Content-Type", "application/json")
	reqCSRF.Header.Set("Origin", origin)
	reqCSRF.Header.Set("X-CSRF-Token", "0000")
	resp, _ = http.DefaultClient.Do(reqCSRF)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for bad CSRF, got %d", resp.StatusCode)
	}

	// 6. Oversized value (>MaxBytes=64) -> 422 and allows retry/cancel.
	big := strings.Repeat("x", 65)
	reqBig, _ := http.NewRequest(http.MethodPost, info.URL+"/submit", strings.NewReader(`{"values":{"value":"`+big+`"}}`))
	reqBig.Header.Set("Content-Type", "application/json")
	reqBig.Header.Set("Origin", origin)
	reqBig.Header.Set("X-CSRF-Token", csrf)
	resp, _ = http.DefaultClient.Do(reqBig)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for oversized field, got %d", resp.StatusCode)
	}

	// 7. Cancel endpoint cleanly closes session.
	reqCancel, _ := http.NewRequest(http.MethodPost, info.URL+"/cancel", strings.NewReader("{}"))
	reqCancel.Header.Set("Content-Type", "application/json")
	reqCancel.Header.Set("Origin", origin)
	reqCancel.Header.Set("X-CSRF-Token", csrf)
	resp, _ = http.DefaultClient.Do(reqCancel)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for cancel, got %d", resp.StatusCode)
	}

	out := <-doneCh
	if !errors.Is(out.err, ErrCancelled) {
		t.Fatalf("expected ErrCancelled, got %v", out.err)
	}
}

func TestRunRetryableValidationThenSuccessAndTimeout(t *testing.T) {
	calls := 0
	info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(_ context.Context, values map[string]string) (SubmitResult, error) {
		calls++
		if calls == 1 {
			return SubmitResult{}, &ValidationError{Message: "密钥前缀不合法，请重新输入"}
		}
		if values["value"] != "valid-secret" {
			t.Errorf("unexpected second value: %q", values["value"])
		}
		return SubmitResult{Title: "ok"}, nil
	})
	_, _, csrf := fetchFormAndCSRF(t, info.URL)
	u, _ := url.Parse(info.URL)
	origin := "http://" + u.Host

	post := func(val string) int {
		b, _ := json.Marshal(map[string]any{"values": map[string]string{"value": val}})
		req, _ := http.NewRequest(http.MethodPost, info.URL+"/submit", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		req.Header.Set("X-CSRF-Token", csrf)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if code := post("bad"); code != http.StatusUnprocessableEntity {
		t.Fatalf("first submit expected 422, got %d", code)
	}
	if code := post("valid-secret"); code != http.StatusOK {
		t.Fatalf("second submit expected 200, got %d", code)
	}
	if out := <-doneCh; out.err != nil {
		t.Fatalf("expected success after retry, got %v", out.err)
	}

	// Timeout check.
	short := baseTestSpec()
	short.Timeout = 80 * time.Millisecond
	_, err := Run(context.Background(), short, nil, func(_ context.Context, _ map[string]string) (SubmitResult, error) {
		return SubmitResult{}, nil
	})
	if !errors.Is(err, ErrTimedOut) {
		t.Fatalf("expected ErrTimedOut, got %v", err)
	}
}
