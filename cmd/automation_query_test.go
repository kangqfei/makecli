package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAutomationQueriesAndStatus(t *testing.T) {
	for _, tc := range []struct {
		args         []string
		path, target string
		fields       map[string]any
	}{
		{[]string{"list", "--page", "2", "--size", "5", "--keyword", "orders", "--trigger-type", "Make.Trigger.RecordCreated", "--status", "enabled"}, "/workflow/v1/automation/task/page", "", map[string]any{"keyword": "orders", "status": "enabled", "triggerTypes": []any{"Make.Trigger.RecordCreated"}, "pagination": map[string]any{"page": 2, "size": 5}}},
		{[]string{"run", "list", "--key", "orders", "--from", "2026-01-01T00:00:00Z"}, "/workflow/v1/automation/runtime-log/run/list", "", map[string]any{"key": "orders", "startedAtFrom": "2026-01-01T00:00:00Z", "pagination": map[string]any{"page": 1, "size": 20}}},
		{[]string{"run", "get", "9007199254740993"}, "/workflow/v1/automation/runtime-log/run/get", "", map[string]any{"runId": "9007199254740993"}},
		{[]string{"disable", "orders"}, "/meta/v1/automation", "MakeService.StatusResource", map[string]any{"key": "orders", "type": "Make.Automation", "status": "disabled"}},
		{[]string{"enable", "orders", "--confirm"}, "/meta/v1/automation", "MakeService.StatusResource", map[string]any{"key": "orders", "type": "Make.Automation", "status": "enabled"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			calls := 0
			target := "sales_preview"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/make/meta/v1/app" {
					_, _ = fmt.Fprint(w, `{"code":200,"data":{"key":"sales","meta":{"pairAppKey":"sales_preview"}}}`)
					return
				}
				if r.Header.Get("X-Make-App-Key") != target {
					t.Error("missing resolved app scope")
				}
				if r.Header.Get("X-Make-Target") == "MakeService.GetResource" {
					if err := json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"key": "orders", "appKey": target, "status": tc.fields["status"]}}); err != nil {
						t.Error(err)
					}
					return
				}
				calls++
				if r.Method != "POST" || r.URL.Path != "/api/make"+tc.path || r.Header.Get("X-Make-Target") != tc.target {
					t.Errorf("wrong routing: %s", r.URL.Path)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				tc.fields["appKey"] = target
				got, _ := json.Marshal(body)
				want, _ := json.Marshal(tc.fields)
				if !bytes.Equal(got, want) {
					t.Errorf("body=%s want=%s", got, want)
				}
				switch tc.args[0] {
				case "run":
					if tc.args[1] == "get" {
						_, _ = fmt.Fprint(w, `{"code":200,"data":{"recordReady":false}}`)
						return
					}
					fallthrough
				case "list":
					_, _ = fmt.Fprint(w, `{"code":200,"data":[],"pagination":{"total":0}}`)
				default:
					_, _ = fmt.Fprint(w, `{"code":200,"data":{}}`)
				}
			}))
			defer srv.Close()
			root := agentCreateTestRoot(t, srv.URL)
			root.AddCommand(newAutomationCmd())
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetArgs(append(append([]string{"automation"}, tc.args...), "--app", "sales"))
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			if calls != 1 || !json.Valid(out.Bytes()) {
				t.Errorf("calls=%d, out=%s", calls, out.String())
			}
			if tc.args[0] == "list" && !strings.Contains(out.String(), "pagination") {
				t.Error("lost pagination")
			}
			if tc.args[0] == "run" && tc.args[1] == "get" && !strings.Contains(out.String(), "false") {
				t.Error("lost not-ready status")
			}
		})
	}
}

func TestAutomationMissingBetaDoesNotUseProduction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/make/meta/v1/app" {
			t.Errorf("unexpected request after app lookup: %s", r.URL.Path)
		}
		_, _ = fmt.Fprint(w, `{"code":200,"data":{"key":"sales"}}`)
	}))
	defer srv.Close()
	root := agentCreateTestRoot(t, srv.URL)
	root.AddCommand(newAutomationCmd())
	root.SetArgs([]string{"automation", "enable", "orders", "--confirm", "--app", "sales"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "has no beta environment") || !strings.Contains(err.Error(), "--appRole prod") {
		t.Fatalf("expected an actionable missing environment error, got %v", err)
	}
}

func TestAutomationDefinitionInput(t *testing.T) {
	for _, tc := range []struct {
		doc   string
		valid bool
	}{
		{`{"key":"orders","type":"Make.Automation","properties":{"id":999999999999999999999}}`, true},
		{"key: orders\ntype: Make.Automation\nproperties: {}\n---\nkey: other", false},
		{"key: orders\nkey: other\ntype: Make.Automation\nproperties: {}", false},
		{"key: orders\ntype: Make.Entity\nproperties: {}", false},
	} {
		p := filepath.Join(t.TempDir(), "order")
		if err := os.WriteFile(p, []byte(tc.doc), 0600); err != nil {
			t.Fatal(err)
		}
		d, err := loadAutomation(p)
		if (err == nil) != tc.valid {
			t.Fatalf("err=%v", err)
		}
		if tc.valid {
			raw, _ := json.Marshal(d)
			if !bytes.Contains(raw, []byte("999999999999999999999")) {
				t.Fatal("rounded id")
			}
		}
	}
}
