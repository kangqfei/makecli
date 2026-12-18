/**
 * [INPUT]: 依赖 event.go、cmd 的测试辅助、net/http/httptest
 * [OUTPUT]: 覆盖事件命令的请求、输出、通知时间范围、权限错误和重试计数约束
 * [POS]: cmd/event 的 CLI 到 HTTP 契约测试
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const eventTestAppMetadata = `{"code":200,"data":{"key":"demo","meta":{"appRole":"prod","pairAppKey":"preview_demo"}}}`

func respondEventTestApp(t *testing.T, w http.ResponseWriter, r *http.Request) bool {
	t.Helper()
	if r.URL.Path != "/api/make/meta/v1/app" {
		return false
	}
	var req struct{ Key string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Error(err)
	}
	if req.Key != "demo" || r.Header.Get("X-Make-App-Key") != "demo" || r.Header.Get("X-Make-Target") != "MakeService.GetResource" {
		t.Error("expected metadata lookup for the main app key")
	}
	_, _ = io.WriteString(w, eventTestAppMetadata)
	return true
}

func TestEventCommands(t *testing.T) {
	tests := []struct {
		name, path, target, body, response string
		args, want, absent                 []string
	}{
		{
			name: "catalog", path: "event-catalog", target: "GetResource",
			args: []string{"catalog", "list", "--output", "table"}, body: `{"appKey":"preview_demo"}`,
			response: `{"code":200,"data":{"appKey":"preview_demo","objects":[{"key":"customer","name":"客户","eventTypes":["make.record.updated"]}]}}`,
			want:     []string{"客户", "customer", "make.record.updated", "A new record was created.", "A record was deleted in Make"},
		},
		{
			name: "subscription list", path: "subscription", target: "ListResources",
			args:     []string{"subscription", "list", "--name", "同步", "--page", "2", "--size", "10"},
			body:     `{"appKey":"preview_demo","name":"同步","pagination":{"page":2,"size":10}}`,
			response: `{"code":200,"data":[{"appKey":"preview_demo","subscriptionId":"sub-1","name":"客户同步","callback":{"url":"https://receiver.example/hook"},"eventSubscriptions":[{"entityKey":"customer","eventTypes":["make.record.updated"]}]}],"pagination":{"page":2,"size":10,"total":12}}`,
			want:     []string{`"subscriptionId": "sub-1"`, `"entityKey": "customer"`, `"count": 1`, `"total": 12`},
		},
		{
			name: "subscription detail", path: "subscription", target: "GetResource",
			args:     []string{"subscription", "get", "sub-1", "--output", "table"},
			body:     `{"appKey":"preview_demo","subscriptionId":"sub-1"}`,
			response: `{"code":200,"data":{"appKey":"preview_demo","subscriptionId":"sub-1","name":"客户同步","configVersion":"3","callback":{"url":"https://receiver.example/hook","encryptionEnabled":true},"eventSubscriptions":[{"itemId":"item-1","entityKey":"customer","eventTypes":["make.record.created"],"deliverySummary":{"pendingCount":4,"blockedNotificationId":"notice-1"}}]}}`,
			want:     []string{"客户同步", "https://receiver.example/hook", "make.record.created", "notice-1"},
		},
		{
			name: "notification filters", path: "notification", target: "ListResources",
			args: []string{"notification", "list", "--record-id", "9007199254740993", "--status", "BLOCKED,PROCESS_BLOCKED",
				"--subscription-id", "sub-1", "--entity", "customer", "--notification-id", "notice-1",
				"--event-time-from", "2026-12-01T00:00:00Z", "--event-time-to", "2026-12-02T00:00:00Z"},
			body:     `{"appKey":"preview_demo","subscriptionId":"sub-1","entityKey":"customer","recordID":"9007199254740993","notificationId":"notice-1","statuses":["BLOCKED","PROCESS_BLOCKED"],"eventTimeFrom":"2026-12-01T00:00:00Z","eventTimeTo":"2026-12-02T00:00:00Z","pagination":{"page":1,"size":20}}`,
			response: `{"code":200,"data":[],"pagination":{"page":1,"size":20,"total":0}}`,
			want:     []string{`"data": []`, `"count": 0`},
		},
		{
			name: "notification table shows event types and record IDs", path: "notification", target: "ListResources",
			args: []string{"notification", "list", "--output", "table"}, body: `{"appKey":"preview_demo","pagination":{"page":1,"size":20}}`,
			response: `{"code":200,"data":[
				{"notificationId":"notice-create","entityKey":"customer","recordID":"9007199254740993","eventType":"make.record.created"},
				{"notificationId":"notice-update","entityKey":"customer","recordID":"9007199254740993","eventType":"make.record.updated"},
				{"notificationId":"notice-delete","entityKey":"customer","recordID":"9007199254740993","eventType":"make.record.deleted"}
			],"pagination":{"page":1,"size":20,"total":3}}`,
			want: []string{"EVENT", "RECORD ID", "Created", "Updated", "Deleted", "9007199254740993"},
		},
		{
			name: "notification summary", path: "notification", target: "GetResource",
			args:     []string{"notification", "get", "notice-1"},
			body:     `{"appKey":"preview_demo","notificationId":"notice-1","includePayload":false}`,
			response: `{"code":200,"data":{"appKey":"preview_demo","notificationId":"notice-1","recordID":"9007199254740993","status":"BLOCKED","attemptCount":1,"payloadText":"unexpected request body","payloadHash":"sha256:example","attempts":[{"attemptNo":1,"httpStatus":503,"durationMs":180,"responsePreviewAvailable":true,"responseBodyPreview":"unexpected response body"}],"canRetry":true}}`,
			want:     []string{`"recordID": "9007199254740993"`, `"httpStatus": 503`, `"canRetry": true`},
			absent:   []string{`"payloadText"`, `"payloadHash"`, `"responseBodyPreview"`},
		},
		{
			name: "notification body", path: "notification", target: "GetResource",
			args:     []string{"notification", "get", "notice-1", "--include-payload", "--output", "table"},
			body:     `{"appKey":"preview_demo","notificationId":"notice-1","includePayload":true}`,
			response: `{"code":200,"data":{"appKey":"preview_demo","notificationId":"notice-1","status":"BLOCKED","payloadText":"{\"recordID\":9007199254740993}","attempts":[{"attemptNo":1,"httpStatus":503,"durationMs":180,"responseHeaders":{"x-request-id":"test-receiver"},"responseBodyPreview":"{\"error\":\"not ready\"}"}]}}`,
			want:     []string{"HTTP 503", "180 ms", "test-receiver", `"error": "not ready"`, `"recordID": 9007199254740993`},
		},
		{
			name: "delivery retry", path: "notification", target: "StatusResource",
			args:     []string{"notification", "retry", "notice-1", "--reason", "Receiver recovered", "--expected-attempt-count", "1"},
			body:     `{"appKey":"preview_demo","notificationId":"notice-1","action":"RETRY","reason":"Receiver recovered","expectedAttemptCount":1}`,
			response: `{"code":200,"data":{"notificationId":"notice-1","status":"RETRY_WAIT","attemptCount":1,"autoAttemptCount":0,"processAttemptCount":0,"nextRetryAt":"2026-12-01T10:51:10Z"}}`,
			want:     []string{`"notificationId": "notice-1"`, `"status": "RETRY_WAIT"`},
		},
		{
			name: "processing retry at zero", path: "notification", target: "StatusResource",
			args:     []string{"notification", "retry", "notice-1", "--reason", "Dependency restored", "--expected-process-attempt-count", "0", "--output", "table"},
			body:     `{"appKey":"preview_demo","notificationId":"notice-1","action":"RETRY","reason":"Dependency restored","expectedProcessAttemptCount":0}`,
			response: `{"code":200,"data":{"notificationId":"notice-1","status":"PROCESS_BLOCKED","attemptCount":0,"autoAttemptCount":0,"processAttemptCount":0,"nextRetryAt":"2026-12-01T10:51:10Z"}}`,
			want:     []string{"Retry scheduled", "notice-1", "2026-12-01T10:51:10Z"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if respondEventTestApp(t, w, r) {
					return
				}
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/api/make/change/v1/"+tt.path || r.URL.RawQuery != "" ||
					r.Header.Get("X-Make-Target") != "MakeService."+tt.target {
					t.Errorf("unexpected route: %s %s %s", r.Method, r.URL, r.Header.Get("X-Make-Target"))
				}
				if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("X-Make-App-Key") != "preview_demo" ||
					r.Header.Get("X-Make-Source") != "cli" || r.Header.Get("X-Log-Id") == "" {
					t.Error("expected common CLI authentication, app and trace headers")
				}
				var got, want map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				if err := json.Unmarshal([]byte(tt.body), &want); err != nil {
					t.Error(err)
				}
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(want)
				if !bytes.Equal(gotJSON, wantJSON) {
					t.Errorf("body = %s, want %s", gotJSON, wantJSON)
				}
				_, _ = io.WriteString(w, tt.response)
			}))
			defer srv.Close()
			root := agentCreateTestRoot(t, srv.URL)
			root.AddCommand(newEventCmd())
			root.SetArgs(append(append([]string{"--context", "test", "event"}, tt.args...), "--app", "demo"))
			stubStdoutTerminal(t, false)
			var err error
			out := captureStdout(t, func() { err = root.Execute() })
			if err != nil || calls.Load() != 1 {
				t.Fatalf("expected one request, calls = %d, err = %v", calls.Load(), err)
			}
			for _, value := range tt.want {
				if !strings.Contains(out, value) {
					t.Errorf("output missing %q: %s", value, out)
				}
			}
			for _, value := range tt.absent {
				if strings.Contains(out, value) {
					t.Errorf("output unexpectedly includes %q: %s", value, out)
				}
			}
		})
	}
}

func TestEventCatalogHelpExplainsRecordEvents(t *testing.T) {
	cmd := newEventCatalogCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list", "--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"event catalog list", "make.record.created", "make.record.updated", "a deleted record is restored", "make.record.deleted"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("catalog help missing %q", want)
		}
	}
}

func TestEventSubscriptionUsesExplicitProdEnvironment(t *testing.T) {
	enterAppDir(t, "other_app")
	var metaCalls, changeCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if respondEventTestApp(t, w, r) {
			metaCalls.Add(1)
			return
		}
		changeCalls.Add(1)
		var req struct{ AppKey, SubscriptionID string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/api/make/change/v1/subscription" || r.Header.Get("X-Make-App-Key") != "demo" || req.AppKey != "demo" || req.SubscriptionID != "sub-1" {
			t.Errorf("expected the subscription in the requested App's Prod environment, got %+v", req)
		}
		_, _ = io.WriteString(w, `{"code":200,"data":{"appKey":"demo","subscriptionId":"sub-1"}}`)
	}))
	defer srv.Close()
	root := agentCreateTestRoot(t, srv.URL)
	root.AddCommand(newEventCmd())
	root.SetOut(io.Discard)
	root.SetArgs([]string{"event", "subscription", "get", "sub-1", "--app", "demo", "--appRole", "prod"})
	if err := root.Execute(); err != nil || metaCalls.Load() != 1 || changeCalls.Load() != 1 {
		t.Fatalf("expected one metadata lookup and one subscription read, got %d and %d, error %v", metaCalls.Load(), changeCalls.Load(), err)
	}
}

func TestEventAppRoleRejectsUnresolvedTargets(t *testing.T) {
	for _, tt := range []struct {
		name, metaResponse, want string
		flags                    []string
	}{
		{"app omitted in project", "", `required flag(s) "app" not set`, nil},
		{"unsupported role", "", "--appRole must be beta or prod", []string{"--app", "demo", "--appRole", "production"}},
		{"no beta pairing", `{"code":200,"data":{"key":"demo"}}`, "has no beta environment", []string{"--app", "demo"}},
		{"direct beta key", `{"code":200,"data":{"key":"demo_beta_","meta":{"appRole":"beta","pairAppKey":"demo"}}}`, "main App key", []string{"--app", "demo_beta_"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			enterAppDir(t, "demo")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.metaResponse == "" || r.URL.Path != "/api/make/meta/v1/app" {
					t.Errorf("unexpected request while resolving app: %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = io.WriteString(w, tt.metaResponse)
			}))
			defer srv.Close()
			root := agentCreateTestRoot(t, srv.URL)
			root.AddCommand(newEventCmd())
			root.SetArgs(append([]string{"event", "subscription", "get", "sub-1"}, tt.flags...))
			if err := root.Execute(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected %q, got %v", tt.want, err)
			}
		})
	}
}

func TestEventErrorsDoNotProduceSuccessOutput(t *testing.T) {
	for _, tt := range []struct {
		name, result, want string
		status             int
		args               []string
	}{
		{"conflict", `{"code":409,"msg":"Refresh the notification","data":{"errorCode":"EVENT_RETRY_CONFLICT"}}`, "EVENT_RETRY_CONFLICT", 409,
			[]string{"notification", "retry", "notice-1", "--reason", "Recovered", "--expected-attempt-count", "1"}},
		{"payload denied", `{"code":403,"data":{"errorCode":"EVENT_FORBIDDEN"}}`, "EVENT_FORBIDDEN", 403,
			[]string{"notification", "get", "notice-1", "--include-payload"}},
		{"business failure", `{"code":503,"data":{"errorCode":"EVENT_DEPENDENCY_UNAVAILABLE"}}`, "EVENT_DEPENDENCY_UNAVAILABLE", 200,
			[]string{"subscription", "list"}},
		{"bad reply", `{"code":200,"data":null}`, "无效的事件", 200,
			[]string{"subscription", "get", "sub-1"}},
		{"wrong app", `{"code":200,"data":{"appKey":"another_app","notificationId":"notice-1"}}`, "无效的事件通知响应", 200,
			[]string{"notification", "get", "notice-1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if respondEventTestApp(t, w, r) {
					return
				}
				calls.Add(1)
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.result)
			}))
			defer srv.Close()
			root := agentCreateTestRoot(t, srv.URL)
			root.AddCommand(newEventCmd())
			root.SetArgs(append(append([]string{"event"}, tt.args...), "--app", "demo", "--output", "json"))
			var err error
			out := captureStdout(t, func() { err = root.Execute() })
			if calls.Load() != 1 || ExitCode(err) != 1 || !strings.Contains(err.Error(), tt.want) || out != "" {
				t.Errorf("calls = %d, err = %v, stdout = %q; expected %s", calls.Load(), err, out, tt.want)
			}
		})
	}
}

func TestEventNotificationTimeRange(t *testing.T) {
	const from = "2026-12-15T06:00:00Z"
	const to = "2026-12-15T06:30:00Z"
	cmd := newEventNotificationListCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"requires --event-time-to", "requires --event-time-from", "inclusive", "exclusive", "--event-time-from " + from + " --event-time-to " + to} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing help: %s", want)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid range should not issue requests")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--event-time-from", from}, "缺少 --event-time-to"},
		{[]string{"--event-time-to", to}, "缺少 --event-time-from"},
		{[]string{"--event-time-from=", "--event-time-to", to}, "--event-time-from 必须"},
		{[]string{"--event-time-from", from, "--event-time-to", "bad"}, "--event-time-to 必须"},
		{[]string{"--event-time-from", from, "--event-time-to", "2026-12-15T14:00:00+08:00"}, "必须早于"},
		{[]string{"--event-time-from", to, "--event-time-to", from}, "必须早于"},
	} {
		cmd := agentCreateTestRoot(t, srv.URL)
		cmd.AddCommand(newEventCmd())
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{"event", "notification", "list", "--app", "demo"}, tc.args...))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "--event-time-from "+from+" --event-time-to "+to) {
			t.Errorf("%v: expected %q and example, got %v", tc.args, tc.want, err)
		}
	}
}

func TestEventRetryRequiresExactlyOneExpectedCount(t *testing.T) {
	for _, flags := range [][]string{
		{},
		{"--expected-attempt-count", "1", "--expected-process-attempt-count", "0"},
		{"--expected-attempt-count", "-1"},
	} {
		root := agentCreateTestRoot(t, "http://unused.test")
		root.AddCommand(newEventCmd())
		root.SetArgs(append([]string{"event", "notification", "retry", "notice-1", "--app", "demo", "--reason", "Recovered"}, flags...))
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "--expected-attempt-count") {
			t.Errorf("flags %v: expected a local count validation error, got %v", flags, err)
		}
	}
}

func TestEventDebugHidesFrozenPayloadAndPreview(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if respondEventTestApp(t, w, r) {
			return
		}
		_, _ = io.WriteString(w, `{"code":200,"data":{"appKey":"demo","notificationId":"notice-1","payloadText":"private-customer-data","attempts":[{"attemptNo":1,"responseBodyPreview":"private-response-text"}]}}`)
	}))
	defer srv.Close()
	root := agentCreateTestRoot(t, srv.URL)
	root.AddCommand(newEventCmd())
	root.SetArgs([]string{"event", "notification", "get", "notice-1", "--app", "demo", "--appRole", "prod", "--include-payload", "--output", "json"})
	oldDebug := DebugMode
	DebugMode = true
	t.Cleanup(func() { DebugMode = oldDebug })
	var out string
	debug := captureStderr(t, func() {
		out = captureStdout(t, func() {
			if err := root.Execute(); err != nil {
				t.Error(err)
			}
		})
	})
	for _, value := range []string{"private-customer-data", "private-response-text"} {
		if strings.Contains(debug, value) || !strings.Contains(out, value) {
			t.Errorf("expected %q only in requested output", value)
		}
	}
	if !strings.Contains(debug, "/change/v1/notification") || !strings.Contains(debug, "redacted") {
		t.Error("expected route diagnostics with bodies redacted")
	}
	if !strings.Contains(debug, "/meta/v1/app") || strings.Contains(debug, "test-token") {
		t.Error("expected app lookup diagnostics with credentials redacted")
	}
}
