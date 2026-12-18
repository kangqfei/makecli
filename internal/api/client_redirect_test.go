package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestClientBlocksCrossOriginRedirect(t *testing.T) {
	var attackerHits atomic.Int32
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer attacker.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attacker.URL+"/steal?token=redir-tok-canary&access_token=redir-at-canary#id_token=redir-frag-canary", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	client := New(origin.URL+"/api/make", "tok-never-leak")
	_, _, err := client.ListAgentModels(1, 20)
	if err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect error, got %v", err)
	}
	for _, canary := range []string{"redir-tok-canary", "redir-at-canary", "redir-frag-canary"} {
		if strings.Contains(err.Error(), canary) {
			t.Fatalf("redirect error leaked sensitive URL component %q: %v", canary, err)
		}
	}
	if attackerHits.Load() != 0 {
		t.Fatalf("attacker server received %d requests after redirect should have been blocked", attackerHits.Load())
	}
}

func TestMalformedBaseURLAndMalformedLocationDoNotLeakSecrets(t *testing.T) {
	const (
		baseCanary   = "BASE_CANARY_987654"
		locCanary    = "LOC_CANARY_987654"
		apiKeyCanary = "APIKEY_CANARY_987654"
	)

	t.Run("malformed baseURL fails before request construction in RPC and OCR without leaking canary", func(t *testing.T) {
		var hits atomic.Int32
		c := New("https://demo.invalid/%zz?token="+baseCanary+"&api-key="+apiKeyCanary, "tok-test")
		c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
			hits.Add(1)
			return testResponse(200, `{"code":200,"data":[]}`), nil
		})
		_, _, rpcErr := c.ListAgentModels(1, 10)
		_, ocrErr := c.OCR("doc.pdf", strings.NewReader("pdf"), OCROptions{})
		if rpcErr == nil || ocrErr == nil {
			t.Fatalf("expected malformed baseURL errors, got rpc=%v ocr=%v", rpcErr, ocrErr)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP requests, got %d", hits.Load())
		}
		combined := rpcErr.Error() + "\n" + ocrErr.Error()
		for _, canary := range []string{baseCanary, apiKeyCanary} {
			if strings.Contains(combined, canary) {
				t.Fatalf("malformed baseURL canary %q leaked:\n%s", canary, combined)
			}
		}
	})

	t.Run("malformed Location header and api-key redirect query are sanitized", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			location string
		}{
			{"malformed Location escape", "https://evil.invalid/%zz?token=" + locCanary},
			{"hyphenated api-key redirect query", "https://evil.invalid/cb?api-key=" + apiKeyCanary + "&access-token=" + locCanary},
			{"opaque credential URL Location", "https:demo:" + locCanary + "@demo.invalid"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Location", tc.location)
					w.WriteHeader(http.StatusFound)
				}))
				defer srv.Close()

				c := New(srv.URL+"/api/make", "tok-test")
				_, _, err := c.ListAgentModels(1, 10)
				if err == nil {
					t.Fatal("expected redirect error")
				}
				for _, canary := range []string{locCanary, apiKeyCanary} {
					if strings.Contains(err.Error(), canary) {
						t.Fatalf("redirect error leaked %q: %v", canary, err)
					}
				}
			})
		}
	})
}

func TestClientBlocksSameOriginCrossPathRedirect(t *testing.T) {
	var agentHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/make/agent/v1/") {
			agentHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/api/make/agent/v1/agent", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	// Meta 请求带有 X-Dry-Run 与 ?appRole=beta；若同源 307 重定向到 /agent/v1/* 必须被拒绝。
	client := New(srv.URL+"/api/make", "tok-test", WithDryRun(true), WithAppRole(RoleBeta))
	err := client.CreateEntity("order", "Order", "shop", EntityProperties{})
	if err == nil || !strings.Contains(err.Error(), "refusing HTTP redirect") {
		t.Fatalf("expected same-origin redirect refusal, got %v", err)
	}
	if agentHits.Load() != 0 {
		t.Fatalf("agent endpoint received %d redirected requests", agentHits.Load())
	}
}

func TestClientValidateRequestURLGuards(t *testing.T) {
	tests := []struct {
		name            string
		baseURL         string
		savedCredOrigin string
		reqURL          string
		wantErr         string
	}{
		{
			name:            "blocks cross-host saved credential exfiltration",
			savedCredOrigin: "https://make.example.com",
			reqURL:          "https://attacker.example.com/api/make/agent/v1/model",
			wantErr:         "refusing to send saved credentials",
		},
		{
			name:            "blocks loopback override with non-loopback saved credentials (127.0.0.1)",
			savedCredOrigin: "https://make.example.com",
			reqURL:          "http://127.0.0.1:18080/api/make/agent/v1/model",
			wantErr:         "refusing to send saved credentials",
		},
		{
			name:            "blocks localhost override with non-loopback saved credentials",
			savedCredOrigin: "https://make.example.com",
			reqURL:          "http://localhost:8080/api/make/agent/v1/model",
			wantErr:         "refusing to send saved credentials",
		},
		{
			name:            "blocks IPv6 loopback override with non-loopback saved credentials",
			savedCredOrigin: "https://make.example.com",
			reqURL:          "http://[::1]:8080/api/make/agent/v1/model",
			wantErr:         "refusing to send saved credentials",
		},
		{
			name:            "blocks IPv4-mapped IPv6 loopback override with non-loopback saved credentials",
			savedCredOrigin: "https://make.example.com",
			reqURL:          "http://[::ffff:127.0.0.1]:8080/api/make/agent/v1/model",
			wantErr:         "refusing to send saved credentials",
		},
		{
			name:            "blocks different port on same host with saved credentials",
			savedCredOrigin: "https://make.example.com:8443",
			reqURL:          "https://make.example.com:9443/api/make/agent/v1/model",
			wantErr:         "refusing to send saved credentials",
		},
		{
			name:            "blocks HTTP downgrade of saved HTTPS origin",
			savedCredOrigin: "https://localhost:8080",
			reqURL:          "http://localhost:8080/api/make/agent/v1/model",
			wantErr:         "refusing to send saved credentials",
		},
		{
			name:            "fails closed on malformed saved credential origin (missing scheme)",
			savedCredOrigin: "meta.dev.example.com",
			reqURL:          "https://attacker.example.com/api/make/agent/v1/model",
			wantErr:         "invalid trusted credential origin",
		},
		{
			name:            "fails closed on empty saved credential origin",
			savedCredOrigin: "   ",
			reqURL:          "https://attacker.example.com/api/make/agent/v1/model",
			wantErr:         "invalid trusted credential origin",
		},
		{
			name:    "blocks plaintext http on non-loopback host",
			reqURL:  "http://attacker.example.com/api/make/agent/v1/model",
			wantErr: "plaintext http://",
		},
		{
			name:    "blocks non-http scheme",
			reqURL:  "file:///etc/passwd",
			wantErr: "unsupported server URL scheme",
		},
		{
			name:    "blocks embedded userinfo in request URL",
			reqURL:  "https://user:secret-canary@make.example.com/api/make/agent/v1/model",
			wantErr: "embedded userinfo",
		},
		{
			name:    "blocks query string in configured base URL",
			baseURL: "https://make.example.com/api/make?token=secret-canary",
			reqURL:  "https://make.example.com/api/make/agent/v1/model",
			wantErr: "must not include query or fragment",
		},
		{
			name:    "blocks fragment in configured base URL",
			baseURL: "https://make.example.com/api/make#frag",
			reqURL:  "https://make.example.com/api/make/agent/v1/model",
			wantErr: "must not include query or fragment",
		},
		{
			name:            "allows same-origin https with default port normalized",
			savedCredOrigin: "https://make.example.com",
			reqURL:          "https://make.example.com:443/api/make/agent/v1/model",
		},
		{
			name:            "allows same-origin loopback when profile explicitly configured for loopback",
			savedCredOrigin: "http://127.0.0.1:18080",
			reqURL:          "http://127.0.0.1:18080/api/make/agent/v1/model",
		},
		{
			name:            "allows IPv4-mapped IPv6 matching normalized IPv4 loopback origin",
			savedCredOrigin: "http://127.0.0.1:18080",
			reqURL:          "http://[::ffff:127.0.0.1]:18080/api/make/agent/v1/model",
		},
		{
			name:   "allows loopback http with explicit token (savedCredOrigin unset)",
			reqURL: "http://[::1]:18080/api/make/agent/v1/model",
		},
		{
			name:   "allows cross-host https when savedCredOrigin is unset (explicit token)",
			reqURL: "https://staging.example.com/api/make/agent/v1/model",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var opts []Option
			if tc.savedCredOrigin != "" {
				opts = append(opts, WithSavedCredentialOrigin(tc.savedCredOrigin))
			}
			base := tc.baseURL
			if base == "" {
				u, err := url.Parse(tc.reqURL)
				if err != nil {
					t.Fatalf("parse url: %v", err)
				}
				base = u.Scheme + "://" + u.Host
				if u.User != nil {
					base = u.Scheme + "://" + u.User.String() + "@" + u.Host
				}
			}
			c := New(base, "tok-test", opts...)
			u, err := url.Parse(tc.reqURL)
			if err != nil {
				t.Fatalf("parse url: %v", err)
			}
			err = c.validateRequestURL(u)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestValidateGitCloneURL(t *testing.T) {
	tests := []struct {
		name       string
		cloneURL   string
		repoServer string
		wantErr    string
	}{
		{"accepts matching https origin", "https://make-repo.qfei.cn/org/app_beta_.git", "https://make-repo.qfei.cn", ""},
		{"accepts matching https default port", "https://make-repo.qfei.cn:443/org/app_beta_.git", "https://make-repo.qfei.cn", ""},
		{"accepts matching loopback http", "http://127.0.0.1:3000/org/app_beta_.git", "http://127.0.0.1:3000", ""},
		{"rejects untrusted third-party host", "https://evil.example.com/org/app.git", "https://make-repo.qfei.cn", "untrusted host"},
		{"rejects plaintext http on non-loopback", "http://make-repo.qfei.cn/org/app.git", "http://make-repo.qfei.cn", "plaintext http://"},
		{"rejects embedded userinfo", "https://user:pass@make-repo.qfei.cn/org/app.git", "https://make-repo.qfei.cn", "embedded userinfo"},
		{"rejects query string", "https://make-repo.qfei.cn/org/app.git?token=x", "https://make-repo.qfei.cn", "query or fragment"},
		{"rejects file scheme", "file:///tmp/repo.git", "https://make-repo.qfei.cn", "unsupported server URL scheme"},
		{"fails closed on malformed repo server", "https://make-repo.qfei.cn/org/app.git", "make-repo.qfei.cn", "invalid trusted repository server URL"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateGitCloneURL(tc.cloneURL, tc.repoServer)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestDebugRunsAfterURLGuardAndSanitizesURL(t *testing.T) {
	var buf bytes.Buffer
	var hits atomic.Int32
	c := New("https://user:secret-canary@make.example.com/api/make", "tok-secret-canary", WithDebug(true, DebugText))
	c.debug.w = &buf
	c.debug.color = false
	c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		return testResponse(200, `{"code":200,"data":[]}`), nil
	})
	_, _, err := c.ListAgentModels(1, 10)
	if err == nil || !strings.Contains(err.Error(), "embedded userinfo") {
		t.Fatalf("expected userinfo rejection, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests, got %d", hits.Load())
	}
	if buf.Len() != 0 || strings.Contains(buf.String(), "secret-canary") {
		t.Fatalf("debug output must not emit before URL validation passes, got %q", buf.String())
	}

	got := sanitizeDebugURL("https://u:secret-canary@make.example.com/path?appRole=beta&token=tok-canary&code=code-canary")
	if strings.Contains(got, "secret-canary") || strings.Contains(got, "tok-canary") || strings.Contains(got, "code-canary") {
		t.Fatalf("sensitive URL components leaked: %q", got)
	}
	if !strings.Contains(got, "appRole=beta") {
		t.Fatalf("non-sensitive query lost: %q", got)
	}
}

func TestLegacyEndpointsAllowLargeResponsesWhileAgentStaysBounded(t *testing.T) {
	big := strings.Repeat("a", responseLimit+1024)

	t.Run("legacy GetSchema accepts >16MiB response", func(t *testing.T) {
		c := New("https://make.example.com/api/make", "tok-test")
		c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
			body := `{"code":200,"msg":"ok","data":{"app":{"key":"shop","name":"` + big + `"},"entities":[],"relations":[]}}`
			return testResponse(200, body), nil
		})
		schema, err := c.GetSchema("shop")
		if err != nil {
			t.Fatalf("legacy GetSchema should not hit Agent 16MiB cap: %v", err)
		}
		if len(schema.App.Name) != len(big) {
			t.Fatalf("truncated schema payload: got %d, want %d", len(schema.App.Name), len(big))
		}
	})

	t.Run("legacy OCR accepts >16MiB response", func(t *testing.T) {
		c := New("https://make.example.com/api/make", "tok-test")
		c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
			body := `{"code":200,"msg":"ok","data":{"text":"` + big + `"}}`
			return testResponse(200, body), nil
		})
		out, err := c.OCR("invoice.pdf", strings.NewReader("pdf-bytes"), OCROptions{})
		if err != nil {
			t.Fatalf("legacy OCR should not hit Agent 16MiB cap: %v", err)
		}
		if len(out["text"].(string)) != len(big) {
			t.Fatalf("truncated OCR payload")
		}
	})

	t.Run("legacy ListRecords accepts >16MiB response and keeps dry-run/appRole behavior", func(t *testing.T) {
		var gotDryRun, gotAppRole string
		c := New("https://make.example.com/api/make", "tok-test", WithDryRun(true), WithAppRole(RoleBeta))
		c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
			gotDryRun = r.Header.Get("X-Dry-Run")
			gotAppRole = r.URL.Query().Get("appRole")
			body := `{"code":200,"msg":"ok","data":[{"id":"1","note":"` + big + `"}],"pagination":{"total":1}}`
			return testResponse(200, body), nil
		})
		records, total, err := c.ListRecords("shop", "order", ListRecordOpts{Page: 1, Size: 10})
		if err != nil {
			t.Fatalf("legacy ListRecords should not hit Agent 16MiB cap: %v", err)
		}
		if total != 1 || len(records) != 1 || len(records[0]["note"].(string)) != len(big) {
			t.Fatalf("unexpected record payload")
		}
		if gotDryRun != "true" || gotAppRole != RoleBeta {
			t.Fatalf("legacy headers/query lost: X-Dry-Run=%q appRole=%q", gotDryRun, gotAppRole)
		}
	})

	t.Run("agent endpoint rejects >16MiB response", func(t *testing.T) {
		c := New("https://make.example.com/api/make", "tok-test")
		c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
			body := `{"code":200,"msg":"ok","data":{"key":"demo","appKey":"shop","prompt":"` + big + `"}}`
			return testResponse(200, body), nil
		})
		_, err := c.GetAgent("demo", "shop")
		if err == nil || !strings.Contains(err.Error(), "response exceeds") {
			t.Fatalf("expected oversize agent error, got %v", err)
		}
	})
}

func TestAgentNonBusiness404DoesNotUnwrapToErrNotFound(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		body         string
		wantNotFound bool
	}{
		{"gateway HTML 404", 404, "<html><body>404 Not Found</body></html>", false},
		{"empty JSON 404", 404, "{}", false},
		{"incomplete JSON 404 missing reason", 404, `{"code":404,"msg":"not found"}`, false},
		{"incomplete JSON 404 missing msg", 404, `{"code":404,"data":{"reason":"not_found"}}`, false},
		{"JSON 404 with wrong reason", 404, `{"code":404,"msg":"route missing","data":{"reason":"route_not_found"}}`, false},
		{"HTTP 404 with code 500", 404, `{"code":500,"msg":"bad","data":{"reason":"not_found"}}`, false},
		{"valid business 404 not_found", 404, `{"code":404,"msg":"资源不存在","data":{"reason":"not_found"}}`, true},
		{"valid uppercase NOT_FOUND", 404, `{"code":404,"msg":"missing","data":{"reason":"NOT_FOUND"}}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := New("https://make.example.com/api/make", "tok-test")
			c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Status:     http.StatusText(tc.status),
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})
			_, err := c.GetAgent("demo", "shop")
			if err == nil {
				t.Fatal("expected error")
			}
			var ae *AgentError
			if !errors.As(err, &ae) {
				t.Fatalf("expected AgentError, got %T: %v", err, err)
			}
			if got := errors.Is(err, ErrNotFound); got != tc.wantNotFound {
				t.Fatalf("errors.Is(err, ErrNotFound) = %v, want %v (err=%v)", got, tc.wantNotFound, err)
			}
		})
	}
}
