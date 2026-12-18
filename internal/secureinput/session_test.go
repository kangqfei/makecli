package secureinput

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var csrfLineRe = regexp.MustCompile(`const csrf = "([0-9a-f]{64})";`)

type stubAmbiguousErr struct{ msg string }

func (e stubAmbiguousErr) Error() string              { return e.msg }
func (stubAmbiguousErr) AmbiguousSubmitOutcome() bool { return true }

type stubDefiniteErr struct{ msg string }

func (e stubDefiniteErr) Error() string             { return e.msg }
func (stubDefiniteErr) DefiniteSubmitOutcome() bool { return true }

type stubTLSHandshakeTimeoutErr struct{}

func (stubTLSHandshakeTimeoutErr) Error() string   { return "net/http: TLS handshake timeout" }
func (stubTLSHandshakeTimeoutErr) Timeout() bool   { return true }
func (stubTLSHandshakeTimeoutErr) Temporary() bool { return true }

type stubRedactedOuterErr struct {
	msg   string
	cause error
}

func (e stubRedactedOuterErr) Error() string { return e.msg }
func (e stubRedactedOuterErr) Unwrap() error { return e.cause }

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
	for _, want := range []string{"default-src 'none'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'none'", "connect-src 'self'", "style-src 'nonce-", "script-src 'nonce-"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP missing %q: %s", want, csp)
		}
	}
	if strings.Contains(csp, "form-action 'self'") {
		t.Fatalf("CSP must not allow form-action 'self': %s", csp)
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

func postJSON(t *testing.T, endpoint, origin, csrf, body string) (int, map[string]any, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-CSRF-Token", csrf)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var decoded map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&decoded)
	return resp.StatusCode, decoded, nil
}

func waitSignal(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestRunConcurrentDoubleSubmitAndCancelDuringSubmit(t *testing.T) {
	var handlerCalls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})

	info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(_ context.Context, values map[string]string) (SubmitResult, error) {
		if handlerCalls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return SubmitResult{Title: "saved:" + values["value"]}, nil
	})
	_, _, csrf := fetchFormAndCSRF(t, info.URL)
	u, _ := url.Parse(info.URL)
	origin := "http://" + u.Host

	var wg sync.WaitGroup
	var status1, status2, cancelStatus int
	var cancelData map[string]any
	wg.Add(1)
	go func() {
		defer wg.Done()
		var err error
		status1, _, err = postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"first"}}`)
		if err != nil {
			t.Errorf("first submit error: %v", err)
		}
	}()

	waitSignal(t, entered, "onSubmit entry")
	// Second concurrent submit must receive 409 submit_in_progress without invoking handler.
	var err error
	status2, _, err = postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"second"}}`)
	if err != nil {
		t.Fatalf("second submit transport error: %v", err)
	}
	// Cancel while submitting must also receive 409 submit_in_progress.
	cancelStatus, cancelData, err = postJSON(t, info.URL+"/cancel", origin, csrf, `{}`)
	if err != nil {
		t.Fatalf("cancel during submit transport error: %v", err)
	}

	close(release)
	wg.Wait()

	if status1 != http.StatusOK {
		t.Fatalf("first submit status = %d, want 200", status1)
	}
	if status2 != http.StatusConflict {
		t.Fatalf("second concurrent submit status = %d, want 409", status2)
	}
	if cancelStatus != http.StatusConflict || cancelData["code"] != "submit_in_progress" {
		t.Fatalf("cancel during submit = %d %+v, want 409 submit_in_progress", cancelStatus, cancelData)
	}
	if got := handlerCalls.Load(); got != 1 {
		t.Fatalf("onSubmit called %d times, want 1", got)
	}
	out := <-doneCh
	if out.err != nil || out.result.Title != "saved:first" {
		t.Fatalf("unexpected Run outcome: %+v", out)
	}
	// After Run returns, listener must be closed.
	if resp, err := http.Get(info.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected closed listener after Run returned, got HTTP %d", resp.StatusCode)
	}
}

func TestRunInFlightCancelAndTimeoutPropagateBaseContext(t *testing.T) {
	t.Run("parent cancel propagates to onSubmit ctx and reports unknown outcome", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		entered := make(chan struct{})
		info, doneCh := startTestSession(t, ctx, baseTestSpec(), func(submitCtx context.Context, _ map[string]string) (SubmitResult, error) {
			close(entered)
			<-submitCtx.Done()
			return SubmitResult{}, submitCtx.Err()
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		go func() {
			_, _, _ = postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"inflight"}}`)
		}()
		waitSignal(t, entered, "onSubmit entry")
		cancel()

		out := <-doneCh
		if !errors.Is(out.err, ErrSubmitOutcomeUnknown) || !errors.Is(out.err, ErrCancelled) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown wrapping ErrCancelled, got: %v", out.err)
		}
	})

	t.Run("session timeout propagates to onSubmit ctx and reports unknown outcome", func(t *testing.T) {
		spec := baseTestSpec()
		spec.Timeout = 250 * time.Millisecond
		entered := make(chan struct{})
		info, doneCh := startTestSession(t, context.Background(), spec, func(submitCtx context.Context, _ map[string]string) (SubmitResult, error) {
			close(entered)
			<-submitCtx.Done()
			return SubmitResult{}, submitCtx.Err()
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		go func() {
			_, _, _ = postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"inflight-timeout"}}`)
		}()
		waitSignal(t, entered, "onSubmit entry")

		out := <-doneCh
		if !errors.Is(out.err, ErrSubmitOutcomeUnknown) || !errors.Is(out.err, ErrTimedOut) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown wrapping ErrTimedOut, got: %v", out.err)
		}
	})

	t.Run("in-flight submit succeeding right at cancel preserves success", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		entered := make(chan struct{})
		info, doneCh := startTestSession(t, ctx, baseTestSpec(), func(submitCtx context.Context, _ map[string]string) (SubmitResult, error) {
			close(entered)
			<-submitCtx.Done()
			return SubmitResult{Title: "already-committed"}, nil
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		go func() {
			_, _, _ = postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"committed"}}`)
		}()
		waitSignal(t, entered, "onSubmit entry")
		cancel()

		out := <-doneCh
		if out.err != nil || out.result.Title != "already-committed" {
			t.Fatalf("expected committed success preserved, got: %+v", out)
		}
	})

	t.Run("independent remote HTTP timeout while session is still open maps to ErrSubmitOutcomeUnknown", func(t *testing.T) {
		info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(_ context.Context, _ map[string]string) (SubmitResult, error) {
			return SubmitResult{}, context.DeadlineExceeded
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		status, data, err := postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"slow-remote"}}`)
		if err != nil || status != http.StatusGatewayTimeout || data["code"] != "submit_outcome_unknown" {
			t.Fatalf("expected 504 submit_outcome_unknown, got status=%d data=%+v err=%v", status, data, err)
		}
		out := <-doneCh
		if !errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown, got: %v", out.err)
		}
	})

	t.Run("browser disconnect while submitting maps to ErrSubmitOutcomeUnknown", func(t *testing.T) {
		entered := make(chan struct{})
		info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(submitCtx context.Context, _ map[string]string) (SubmitResult, error) {
			close(entered)
			<-submitCtx.Done()
			return SubmitResult{}, submitCtx.Err()
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		reqCtx, reqCancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, info.URL+"/submit", strings.NewReader(`{"values":{"value":"disconnect"}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("X-CSRF-Token", csrf)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		waitSignal(t, entered, "onSubmit entry")
		reqCancel()

		out := <-doneCh
		if !errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown on browser disconnect, got: %v", out.err)
		}
	})

	t.Run("real remote http.Client timeout flushes 504 submit_outcome_unknown before WriteTimeout", func(t *testing.T) {
		if serverWriteTimeout <= submitHandlerTimeout || submitHandlerTimeout <= 30*time.Second {
			t.Fatalf("invalid timeout hierarchy: serverWriteTimeout=%v submitHandlerTimeout=%v (must exceed 30s remote client timeout)", serverWriteTimeout, submitHandlerTimeout)
		}
		releaseSlow := make(chan struct{})
		slowRemote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(releaseSlow)
			slowRemote.Close()
		}()

		remoteClient := &http.Client{Timeout: 80 * time.Millisecond}
		info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(submitCtx context.Context, _ map[string]string) (SubmitResult, error) {
			req, _ := http.NewRequestWithContext(submitCtx, http.MethodPost, slowRemote.URL, strings.NewReader(`{}`))
			resp, err := remoteClient.Do(req)
			if err != nil {
				return SubmitResult{}, err
			}
			_ = resp.Body.Close()
			return SubmitResult{Title: "unexpected"}, nil
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		status, data, err := postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"real-timeout"}}`)
		if err != nil || status != http.StatusGatewayTimeout || data["code"] != "submit_outcome_unknown" {
			t.Fatalf("expected real HTTP 504 submit_outcome_unknown, got status=%d data=%+v err=%v", status, data, err)
		}
		out := <-doneCh
		if !errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown, got: %v", out.err)
		}
	})

	t.Run("remote io.EOF during submit maps to 504 submit_outcome_unknown", func(t *testing.T) {
		info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(_ context.Context, _ map[string]string) (SubmitResult, error) {
			return SubmitResult{}, io.EOF
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		status, data, err := postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"eof-remote"}}`)
		if err != nil || status != http.StatusGatewayTimeout || data["code"] != "submit_outcome_unknown" {
			t.Fatalf("expected 504 submit_outcome_unknown on io.EOF, got status=%d data=%+v err=%v", status, data, err)
		}
		out := <-doneCh
		if !errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown on io.EOF, got: %v", out.err)
		}
	})

	t.Run("parent cancel before submit returns ErrCancelled without ErrSubmitOutcomeUnknown", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var called atomic.Bool
		info, doneCh := startTestSession(t, ctx, baseTestSpec(), func(_ context.Context, _ map[string]string) (SubmitResult, error) {
			called.Store(true)
			return SubmitResult{}, nil
		})
		_, _, _ = fetchFormAndCSRF(t, info.URL)
		cancel()

		out := <-doneCh
		if !errors.Is(out.err, ErrCancelled) || errors.Is(out.err, ErrSubmitOutcomeUnknown) || called.Load() {
			t.Fatalf("expected clean ErrCancelled without ErrSubmitOutcomeUnknown, got err=%v called=%v", out.err, called.Load())
		}
	})

	t.Run("real remote TCP reset (ECONNRESET) after POST dispatch maps to 504 submit_outcome_unknown", func(t *testing.T) {
		rstServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("ResponseWriter does not support Hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack failed: %v", err)
				return
			}
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_ = conn.Close()
		}))
		defer rstServer.Close()

		remoteClient := &http.Client{Timeout: 5 * time.Second}
		info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(submitCtx context.Context, _ map[string]string) (SubmitResult, error) {
			req, _ := http.NewRequestWithContext(submitCtx, http.MethodPost, rstServer.URL, strings.NewReader(`{"secret":"x"}`))
			resp, err := remoteClient.Do(req)
			if err != nil {
				return SubmitResult{}, err
			}
			_ = resp.Body.Close()
			return SubmitResult{Title: "unexpected"}, nil
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		status, data, err := postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"rst-case"}}`)
		if err != nil || status != http.StatusGatewayTimeout || data["code"] != "submit_outcome_unknown" {
			t.Fatalf("expected 504 submit_outcome_unknown on TCP RST, got status=%d data=%+v err=%v", status, data, err)
		}
		out := <-doneCh
		if !errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown on TCP RST, got: %v", out.err)
		}
	})

	t.Run("pre-send dial ECONNREFUSED remains definite submit_failed (not ErrSubmitOutcomeUnknown)", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("allocate closed port: %v", err)
		}
		closedAddr := ln.Addr().String()
		_ = ln.Close()

		remoteClient := &http.Client{Timeout: 2 * time.Second}
		info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(submitCtx context.Context, _ map[string]string) (SubmitResult, error) {
			req, _ := http.NewRequestWithContext(submitCtx, http.MethodPost, "http://"+closedAddr+"/api", strings.NewReader(`{}`))
			resp, err := remoteClient.Do(req)
			if err != nil {
				return SubmitResult{}, err
			}
			_ = resp.Body.Close()
			return SubmitResult{Title: "unexpected"}, nil
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		status, data, err := postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"dial-refused"}}`)
		if err != nil || status != http.StatusBadRequest || data["code"] != "submit_failed" {
			t.Fatalf("expected 400 submit_failed on dial ECONNREFUSED, got status=%d data=%+v err=%v", status, data, err)
		}
		out := <-doneCh
		if out.err == nil || errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("dial ECONNREFUSED must NOT wrap ErrSubmitOutcomeUnknown, got: %v", out.err)
		}
	})

	t.Run("m-01: ValidationError racing with parent cancel returns ErrCancelled without ErrSubmitOutcomeUnknown", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		entered := make(chan struct{})
		info, doneCh := startTestSession(t, ctx, baseTestSpec(), func(submitCtx context.Context, _ map[string]string) (SubmitResult, error) {
			close(entered)
			<-submitCtx.Done()
			return SubmitResult{}, &ValidationError{Message: "local whitespace check failed"}
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		go func() {
			_, _, _ = postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"bad"}}`)
		}()
		waitSignal(t, entered, "onSubmit entry")
		cancel()

		out := <-doneCh
		if !errors.Is(out.err, ErrCancelled) || errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected clean ErrCancelled (no ErrSubmitOutcomeUnknown) when ValidationError races cancel, got: %v", out.err)
		}
	})

	t.Run("T-03: parent cancel after complete body read & validation hits pre-onSubmit guard with 410 session_expired without calling onSubmit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var called atomic.Bool
		validatedReady := make(chan struct{})
		releaseGuard := make(chan struct{})
		origHook := onSubmitBeforeGuardTestHook
		onSubmitBeforeGuardTestHook = func() {
			close(validatedReady)
			<-releaseGuard
		}
		defer func() { onSubmitBeforeGuardTestHook = origHook }()

		info, doneCh := startTestSession(t, ctx, baseTestSpec(), func(_ context.Context, _ map[string]string) (SubmitResult, error) {
			called.Store(true)
			return SubmitResult{}, nil
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		var postStatus int
		var postData map[string]any
		var postErr error
		reqDone := make(chan struct{})
		go func() {
			defer close(reqDone)
			postStatus, postData, postErr = postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"valid-secret"}}`)
		}()

		// Deterministic proof: server entered stateSubmitting, completed io.ReadAll, decoded JSON, and passed validateSubmittedValues.
		waitSignal(t, validatedReady, "handleSubmit finished body read and validation")
		cancel()
		close(releaseGuard)

		<-reqDone
		out := <-doneCh
		if postErr != nil || postStatus != http.StatusGone || postData["code"] != "session_expired" {
			t.Fatalf("expected 410 session_expired from pre-onSubmit cancel guard, got status=%d data=%+v err=%v", postStatus, postData, postErr)
		}
		if !errors.Is(out.err, ErrCancelled) || errors.Is(out.err, ErrSubmitOutcomeUnknown) || called.Load() {
			t.Fatalf("expected clean ErrCancelled before onSubmit, got err=%v called=%v", out.err, called.Load())
		}
	})

	t.Run("R5 Major #1: real HTTP/2 RST_STREAM during response body read maps to 504 submit_outcome_unknown", func(t *testing.T) {
		h2Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":200,"data":`))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			// Triggers real HTTP/2 RST_STREAM frame after headers & partial body were sent.
			panic(http.ErrAbortHandler)
		}))
		h2Srv.EnableHTTP2 = true
		h2Srv.StartTLS()
		defer h2Srv.Close()

		var sawHTTP2 atomic.Bool
		h2Client := h2Srv.Client()
		info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(submitCtx context.Context, _ map[string]string) (SubmitResult, error) {
			req, _ := http.NewRequestWithContext(submitCtx, http.MethodPost, h2Srv.URL, strings.NewReader(`{"secret":"x"}`))
			resp, err := h2Client.Do(req)
			if err != nil {
				return SubmitResult{}, err
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.ProtoMajor == 2 {
				sawHTTP2.Store(true)
			}
			_, readErr := io.ReadAll(resp.Body)
			return SubmitResult{}, readErr
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		status, data, err := postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"h2-rst"}}`)
		if err != nil || status != http.StatusGatewayTimeout || data["code"] != "submit_outcome_unknown" {
			t.Fatalf("expected 504 submit_outcome_unknown on HTTP/2 body RST_STREAM, got status=%d data=%+v err=%v", status, data, err)
		}
		if !sawHTTP2.Load() {
			t.Fatalf("expected HTTP/2 protocol in test server")
		}
		out := <-doneCh
		if !errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown on HTTP/2 body RST_STREAM, got: %v", out.err)
		}
	})

	t.Run("R5 Major #1 & Minor #3: AmbiguousOutcomeError maps to 504 while dial-phase reset/timeout/DNS remain definite failures", func(t *testing.T) {
		info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(_ context.Context, _ map[string]string) (SubmitResult, error) {
			return SubmitResult{}, stubAmbiguousErr{msg: "incomplete 200 receipt"}
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		status, data, err := postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"incomplete-200"}}`)
		if err != nil || status != http.StatusGatewayTimeout || data["code"] != "submit_outcome_unknown" {
			t.Fatalf("expected 504 submit_outcome_unknown for AmbiguousOutcomeError, got status=%d data=%+v err=%v", status, data, err)
		}
		out := <-doneCh
		if !errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown, got: %v", out.err)
		}

		// R7 M-01: HTTP/2 pre-header response frame errors (e.g. "http2: frame too large") MUST map to 504 + ErrSubmitOutcomeUnknown.
		h2FrameErr := &url.Error{Op: "Post", URL: "https://example.invalid/api", Err: errors.New("http2: frame too large")}
		info2, doneCh2 := startTestSession(t, context.Background(), baseTestSpec(), func(_ context.Context, _ map[string]string) (SubmitResult, error) {
			return SubmitResult{}, h2FrameErr
		})
		_, _, csrf2 := fetchFormAndCSRF(t, info2.URL)
		u2, _ := url.Parse(info2.URL)
		status2, data2, err2 := postJSON(t, info2.URL+"/submit", "http://"+u2.Host, csrf2, `{"values":{"value":"h2-frame-too-large"}}`)
		if err2 != nil || status2 != http.StatusGatewayTimeout || data2["code"] != "submit_outcome_unknown" {
			t.Fatalf("expected 504 submit_outcome_unknown for http2: frame too large, got status=%d data=%+v err=%v", status2, data2, err2)
		}
		out2 := <-doneCh2
		if !errors.Is(out2.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown for http2: frame too large, got: %v", out2.err)
		}
		if !isAmbiguousSubmitError(errors.New("http2: frame too large")) {
			t.Fatalf("raw http2: frame too large must classify as ambiguous")
		}

		// Dial-phase errors and definite business errors (including messages with "upstream error:"/"downstream error:")
		// MUST NOT be misclassified as ambiguous outcome unknown.
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"dial ECONNRESET", &url.Error{Op: "Post", URL: "https://example.invalid", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNRESET}}},
			{"dial DeadlineExceeded", &url.Error{Op: "Post", URL: "https://example.invalid", Err: &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}}},
			{"DNS timeout", &url.Error{Op: "Post", URL: "https://example.invalid", Err: &net.DNSError{Name: "example.invalid", IsTimeout: true}}},
			{"business upstream error substring", errors.New("upstream error: version conflict")},
			{"business downstream error substring", errors.New("downstream error: forbidden")},
			{"DefiniteOutcomeError carrying http2 text", stubDefiniteErr{msg: "http2: server sent GOAWAY"}},
			{"TLS handshake timeout", &url.Error{Op: "Post", URL: "https://example.invalid", Err: stubTLSHandshakeTimeoutErr{}}},
			{"HTTP/2 pre-send conn failure", &url.Error{Op: "Post", URL: "https://example.invalid", Err: errors.New("http2: client conn could not be established")}},
			{"HTTP/2 pre-send header limit", &url.Error{Op: "Post", URL: "https://example.invalid", Err: errors.New("http2: request header list larger than peer's advertised limit")}},
			{"redacted outer text wrapping pre-send client conn error", stubRedactedOuterErr{msg: "http2: [REDACTED] conn could not be established", cause: &url.Error{Op: "Post", URL: "https://example.invalid", Err: errors.New("http2: client conn could not be established")}}},
			{"redacted outer text wrapping TLS handshake timeout", stubRedactedOuterErr{msg: "net/http: TLS [REDACTED] timeout", cause: &url.Error{Op: "Post", URL: "https://example.invalid", Err: stubTLSHandshakeTimeoutErr{}}}},
		} {
			if isAmbiguousSubmitError(tc.err) {
				t.Errorf("%s: expected definite failure (false), got ambiguous (true)", tc.name)
			}
		}
	})

	t.Run("definite business error does not wrap ErrSubmitOutcomeUnknown", func(t *testing.T) {
		bizErr := errors.New("409 version conflict")
		info, doneCh := startTestSession(t, context.Background(), baseTestSpec(), func(_ context.Context, _ map[string]string) (SubmitResult, error) {
			return SubmitResult{}, bizErr
		})
		_, _, csrf := fetchFormAndCSRF(t, info.URL)
		u, _ := url.Parse(info.URL)
		origin := "http://" + u.Host

		status, data, err := postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"value":"conflict"}}`)
		if err != nil || status != http.StatusBadRequest || data["code"] != "submit_failed" {
			t.Fatalf("expected 400 submit_failed, got status=%d data=%+v err=%v", status, data, err)
		}
		out := <-doneCh
		if !errors.Is(out.err, bizErr) || errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected plain bizErr without ErrSubmitOutcomeUnknown, got: %v", out.err)
		}
	})
}

func TestRunMaxAttemptsExceededAndMaxRunesAndSubSecondRender(t *testing.T) {
	spec := baseTestSpec()
	spec.Fields = []FieldSpec{{Name: "tok", Label: "Token", Secret: true, Required: true, MaxRunes: 4}}
	info, doneCh := startTestSession(t, context.Background(), spec, func(_ context.Context, _ map[string]string) (SubmitResult, error) {
		return SubmitResult{}, &ValidationError{Message: "bad token"}
	})
	_, _, csrf := fetchFormAndCSRF(t, info.URL)
	u, _ := url.Parse(info.URL)
	origin := "http://" + u.Host

	// Attempt 1: >MaxRunes (5 runes) -> 422
	code, _, err := postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"tok":"一二三四五"}}`)
	if err != nil || code != http.StatusUnprocessableEntity {
		t.Fatalf("attempt 1 (>MaxRunes): code=%d err=%v", code, err)
	}
	// Attempts 2..4: valid runes, handler returns ValidationError -> 422
	for attempt := 2; attempt <= 4; attempt++ {
		code, _, err = postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"tok":"abcd"}}`)
		if err != nil || code != http.StatusUnprocessableEntity {
			t.Fatalf("attempt %d: code=%d err=%v", attempt, code, err)
		}
	}
	// Attempt 5: reaches maxSubmitAttempts -> 410 max_attempts_exceeded and closes session
	code, data, err := postJSON(t, info.URL+"/submit", origin, csrf, `{"values":{"tok":"abcd"}}`)
	if err != nil || code != http.StatusGone || data["code"] != "max_attempts_exceeded" {
		t.Fatalf("attempt 5: code=%d data=%+v err=%v", code, data, err)
	}
	out := <-doneCh
	if out.err == nil || !strings.Contains(out.err.Error(), "bad token") {
		t.Fatalf("expected terminal validation error, got %v", out.err)
	}

	// Sub-second remaining timeout must still render HTTP 200 (ceil remaining seconds, not premature 410).
	shortSpec := baseTestSpec()
	shortSpec.Timeout = 450 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	shortInfo, shortDone := startTestSession(t, ctx, shortSpec, func(_ context.Context, _ map[string]string) (SubmitResult, error) {
		return SubmitResult{Title: "ok"}, nil
	})
	body, _, _ := fetchFormAndCSRF(t, shortInfo.URL)
	if !strings.Contains(body, "const initialRemainingMs =") {
		t.Fatalf("expected absolute deadline remainingMs in rendered page")
	}
	cancel()
	<-shortDone
}
