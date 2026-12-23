package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAutomationQueryRequiresData(t *testing.T) {
	for _, tc := range []struct {
		op, reply string
		ok        bool
	}{
		{"list", `{"code":200,"pagination":{"total":0}}`, false},
		{"runs", `{"code":200,"data":null}`, false},
		{"run", `{"code":200,"data":null}`, false},
		{"list", `{"code":200,"data":[],"pagination":{"total":0}}`, true},
		{"run", `{"code":200,"data":{"recordReady":false,"run":null}}`, true},
		{"status", `{"code":200}`, true},
	} {
		t.Run(tc.op+tc.reply, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, tc.reply)
			}))
			defer srv.Close()
			_, err := New(srv.URL, "test").AutomationRequest(context.Background(), tc.op, "app", nil)
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestAutomationRefusesRedirects(t *testing.T) {
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/other" {
					t.Error("unexpected second request")
					return
				}
				http.Redirect(w, r, "/other", code)
			}))
			defer srv.Close()
			client := New(srv.URL, "")
			_, err := client.AutomationRequest(context.Background(), "validate", "app", nil)
			if err != errAutomationRedirect {
				t.Fatalf("expected redirect rejection, got %v", err)
			}
			if _, err := client.GetAutomationAppContext(context.Background(), "app"); err != errAutomationRedirect {
				t.Fatalf("expected app lookup redirect rejection, got %v", err)
			}
		})
	}
}

func TestAutomationRecoveryGatewayHint(t *testing.T) {
	for _, op := range []string{"retry", "replay"} {
		for _, tc := range []struct {
			name   string
			status int
			body   string
			hint   bool
		}{
			{"json", 504, `{"code":504,"msg":"Gateway Timeout"}`, true},
			{"html", 504, "<html>Gateway Timeout</html>", true},
			{"missing code", 504, `{"message":"timeout"}`, true},
			{"misleading success", 504, `{"code":200,"data":{"runId":"42"}}`, true},
			{"wrapped timeout", 200, `{"code":504,"msg":"Gateway Timeout"}`, true},
			{"bad gateway", 502, `{"code":502}`, true},
			{"rejected", 200, `{"code":40000002,"msg":"task disabled"}`, false},
		} {
			t.Run(op+"/"+tc.name, func(t *testing.T) {
				var calls int
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls++
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, tc.body)
				}))
				defer srv.Close()
				_, err := New(srv.URL, "test").AutomationRequest(t.Context(), op, "app", nil)
				if err == nil || calls != 1 {
					t.Fatalf("calls=%d err=%v", calls, err)
				}
				for _, hint := range []string{"automation run get", "do not resend automatically", "same request ID", "--request-id"} {
					if strings.Contains(err.Error(), hint) != tc.hint {
						t.Errorf("hint %q: %v", hint, err)
					}
				}
			})
		}
	}
}
