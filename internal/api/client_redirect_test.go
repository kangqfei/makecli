package api

import (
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
		http.Redirect(w, r, attacker.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	client := New(origin.URL+"/api/make", "tok-never-leak")
	_, _, err := client.ListAgentModels(1, 20)
	if err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect error, got %v", err)
	}
	if attackerHits.Load() != 0 {
		t.Fatalf("attacker server received %d requests after redirect should have been blocked", attackerHits.Load())
	}
}

func TestClientValidateRequestURLGuards(t *testing.T) {
	tests := []struct {
		name            string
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
			name:            "allows same-origin https with default port normalized",
			savedCredOrigin: "https://make.example.com",
			reqURL:          "https://make.example.com:443/api/make/agent/v1/model",
		},
		{
			name:            "allows loopback http for local dev and tests",
			savedCredOrigin: "https://make.example.com",
			reqURL:          "http://127.0.0.1:18080/api/make/agent/v1/model",
		},
		{
			name:            "allows localhost http",
			savedCredOrigin: "https://make.example.com",
			reqURL:          "http://localhost:8080/api/make/agent/v1/model",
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
			c := New(tc.reqURL, "tok-test", opts...)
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
