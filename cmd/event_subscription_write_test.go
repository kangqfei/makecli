/**
 * [INPUT]: 依赖 event_subscription_write.go、cmd 的测试辅助和 net/http/httptest
 * [OUTPUT]: 覆盖事件组帮助示例、文件与内联输入、写入请求、凭据脱敏、版本冲突与删除确认
 * [POS]: cmd/event subscription 写命令的 CLI 到 HTTP 契约测试
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/spf13/cobra"
)

func eventConfigFile(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "subscription.json")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEventGuideMatchesEmbeddedSkills(t *testing.T) {
	old := SkillContentFS
	t.Cleanup(func() { SkillContentFS = old })
	files := fstest.MapFS{}
	SkillContentFS = files
	const ref = "makecli/references/event-subscriptions.md"
	for _, present := range []bool{false, true} {
		if present {
			files[ref] = &fstest.MapFile{Data: []byte("# Event subscriptions")}
		}
		cmd := newEventCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--help"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		help := out.String()
		if strings.Contains(help, "makecli skills read "+ref) != present {
			t.Errorf("embedded reference present=%t", present)
		}
		for _, text := range []string{"app secret", "app deploy", "separate permission", "KSgmwW8uoiAzcIkGz8bcvCMlnrz", "UAWzdsBsToLdyux4DZOcAocgneh"} {
			if !strings.Contains(help, text) {
				t.Errorf("event overview missing %q", text)
			}
		}
	}
}

func TestEventSubscriptionWriteHelpExplainsInputAndSafeRetry(t *testing.T) {
	for _, action := range []string{"create", "update"} {
		t.Run(action, func(t *testing.T) {
			cmd := newEventCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"subscription", action, "--help"})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			help := out.String()
			examples := strings.Split(help, "--data-json '")
			if len(examples) < 2 {
				t.Fatal("missing inline example")
			}
			for _, example := range examples[1:] {
				inline, tail, closed := strings.Cut(example, "'")
				if !closed {
					t.Fatal("unterminated JSON example")
				}
				sample := &cobra.Command{}
				var opts eventSubscriptionWriteOptions
				opts.addFlags(sample)
				args := []string{"--data-json", inline}
				if strings.HasPrefix(tail, " --from-stdin") {
					args = append(args, "--from-stdin")
					sample.SetIn(strings.NewReader(`{"verificationToken":"` + strings.Repeat("t", 32) + `","encryptKey":"` + strings.Repeat("k", 32) + `"}`))
				}
				if err := sample.Flags().Parse(args); err != nil {
					t.Fatal(err)
				}
				if _, err := opts.changes(sample, action == "create"); err != nil {
					t.Fatalf("invalid help example: %v", err)
				}
			}
			if strings.Contains(help, "feishu.cn/") {
				t.Error("keep guide links in the event overview")
			}
			want := []string{"--json", "--data-json", "--from-stdin <", "makecli event --help",
				"timeout", "original --client-request-id"}
			if action == "create" {
				want = append(want, "challenge", "decrypt", "Verification Token is required", "Encrypt Key is optional",
					`{"verificationToken":"<token>"}`, `{"verificationToken":"<token>","encryptKey":"<key>"}`)
			} else {
				want = append(want, "original --expected-version", "complete list", "existing credentials",
					`{"encryptKey":"<key>"}`, "keep the current token")
			}
			for _, text := range want {
				if !strings.Contains(help, text) {
					t.Errorf("help missing %q", text)
				}
			}
		})
	}
}

func TestEventSubscriptionWrites(t *testing.T) {
	t.Run("file", func(t *testing.T) { testEventSubscriptionWrites(t, "--json") })
	t.Run("inline", func(t *testing.T) { testEventSubscriptionWrites(t, "--data-json") })
}

func testEventSubscriptionWrites(t *testing.T, configFlag string) {
	t.Helper()
	token := strings.Repeat("T", 32)
	key := strings.Repeat("K", 32)
	for _, tt := range []struct {
		name, target, config, input, request, response string
		args, want                                     []string
	}{
		{
			name: "create", target: "CreateResource",
			args:     []string{"create", "--from-stdin", "--client-request-id", "create-1"},
			config:   `{"name":"巡店提醒","callback":{"url":"https://receiver.example/events"},"eventSubscriptions":[{"entityKey":"visit","eventTypes":["make.record.created"]}]}`,
			input:    `{"verificationToken":"` + token + `","encryptKey":"` + key + `"}`,
			request:  `{"appKey":"preview_demo","clientRequestId":"create-1","schema":"1.0","name":"巡店提醒","callback":{"url":"https://receiver.example/events","verificationToken":"` + token + `","encryptKey":"` + key + `"},"eventSubscriptions":[{"entityKey":"visit","eventTypes":["make.record.created"]}]}`,
			response: `{"code":200,"data":{"subscriptionId":"sub-1","configVersion":"1"}}`,
			want:     []string{`"subscriptionId": "sub-1"`, `"configVersion": "1"`},
		},
		{
			name: "update explicit removal", target: "UpdateResource",
			args:     []string{"update", "sub-1", "--expected-version", "9007199254740993", "--confirm-removed", "visit", "--client-request-id", "update-1"},
			config:   `{"name":"巡店提醒（更新）","eventSubscriptions":[]}`,
			request:  `{"appKey":"preview_demo","subscriptionId":"sub-1","expectedVersion":"9007199254740993","clientRequestId":"update-1","changes":{"name":"巡店提醒（更新）","eventSubscriptions":[]},"confirmRemoved":["visit"]}`,
			response: `{"code":200,"data":{"subscriptionId":"sub-1","configVersion":"9007199254740994"}}`,
			want:     []string{`"configVersion": "9007199254740994"`},
		},
		{
			name: "update name and credential", target: "UpdateResource",
			args:     []string{"update", "sub-1", "--expected-version", "1", "--from-stdin", "--client-request-id", "rename-rotate-1"},
			config:   `{"name":"巡店记录同步"}`,
			input:    `{"verificationToken":"` + token + `"}`,
			request:  `{"appKey":"preview_demo","subscriptionId":"sub-1","expectedVersion":"1","clientRequestId":"rename-rotate-1","changes":{"name":"巡店记录同步","callback":{"verificationToken":"` + token + `"}}}`,
			response: `{"code":200,"data":{"subscriptionId":"sub-1","configVersion":"2"}}`,
			want:     []string{`"configVersion": "2"`},
		},
		{
			name: "enable encryption without rotating the token", target: "UpdateResource",
			args:     []string{"update", "sub-1", "--expected-version", "7", "--from-stdin", "--client-request-id", "encrypt-1"},
			input:    `{"encryptKey":"` + key + `"}`,
			request:  `{"appKey":"preview_demo","subscriptionId":"sub-1","expectedVersion":"7","clientRequestId":"encrypt-1","changes":{"callback":{"encryptKey":"` + key + `"}}}`,
			response: `{"code":200,"data":{"subscriptionId":"sub-1","configVersion":"8"}}`,
			want:     []string{`"configVersion": "8"`},
		},
		{
			name: "update credentials only", target: "UpdateResource",
			args:     []string{"update", "sub-1", "--expected-version", "1", "--from-stdin", "--client-request-id", "update-secrets-1"},
			input:    `{"verificationToken":"` + token + `","encryptKey":null}`,
			request:  `{"appKey":"preview_demo","subscriptionId":"sub-1","expectedVersion":"1","clientRequestId":"update-secrets-1","changes":{"callback":{"verificationToken":"` + token + `","encryptKey":null}}}`,
			response: `{"code":200,"data":{"subscriptionId":"sub-1","configVersion":"2"}}`,
			want:     []string{`"configVersion": "2"`},
		},
		{
			name: "delete", target: "DeleteResource",
			args:     []string{"delete", "sub-1", "--expected-version", "2", "-y"},
			request:  `{"appKey":"preview_demo","subscriptionId":"sub-1","expectedVersion":"2"}`,
			response: `{"code":200,"data":{"subscriptionId":"sub-1","configVersion":"3","deleted":true}}`,
			want:     []string{`"subscriptionId": "sub-1"`, `"deleted": true`, `"configVersion": "3"`},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if respondEventTestApp(t, w, r) {
					return
				}
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/api/make/change/v1/subscription" ||
					r.Header.Get("X-Make-Target") != "MakeService."+tt.target || r.Header.Get("X-Make-App-Key") != "preview_demo" {
					t.Error("unexpected subscription route or application scope")
				}
				var got, want any
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				if err := json.Unmarshal([]byte(tt.request), &want); err != nil {
					t.Error(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Error("subscription request differs from the expected fields or values")
				}
				_, _ = io.WriteString(w, tt.response)
			}))
			defer srv.Close()
			root := agentCreateTestRoot(t, srv.URL)
			root.AddCommand(newEventCmd())
			root.SetIn(strings.NewReader(tt.input))
			args := append([]string{"event", "subscription"}, tt.args...)
			args = append(args, "--app", "demo", "--output", "json")
			if tt.config != "" {
				config := tt.config
				if configFlag == "--json" {
					config = eventConfigFile(t, config)
				}
				args = append(args, configFlag, config)
			}
			root.SetArgs(args)
			var err error
			out := captureStdout(t, func() { err = root.Execute() })
			if err != nil || calls.Load() != 1 {
				t.Fatalf("expected one write, calls = %d, err = %v", calls.Load(), err)
			}
			for _, want := range tt.want {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in output: %s", want, out)
				}
			}
			if strings.Contains(out, token) || strings.Contains(out, key) {
				t.Error("credentials leaked into the receipt")
			}
		})
	}
}

func TestEventSubscriptionWriteLocalChecks(t *testing.T) {
	for _, tt := range []struct {
		name, config, want string
		args               []string
	}{
		{"delete confirmation", "", "confirmation", []string{"delete", "sub-1", "--expected-version", "2"}},
		{"version", "", "--expected-version", []string{"delete", "sub-1", "--expected-version", "0", "-y"}},
		{"invalid environment", `{}`, "--appRole must be beta or prod", []string{"create", "--appRole", "production", "--from-stdin"}},
		{"config excludes credentials", `{"callback":{"url":"https://receiver.example/events","verificationToken":"should-not-appear"}}`, "verificationToken", []string{"create", "--appRole", "prod", "--from-stdin"}},
		{"empty update", `{}`, "at least one change", []string{"update", "sub-1", "--expected-version", "1"}},
		{"create empty request ID", `{"callback":{"url":"https://receiver.example/events"},"eventSubscriptions":[{"entityKey":"visit","eventTypes":["make.record.created"]}]}`,
			"--client-request-id", []string{"create", "--appRole", "prod", "--from-stdin", "--client-request-id", ""}},
		{"update empty request ID", `{"name":"new name"}`, "--client-request-id",
			[]string{"update", "sub-1", "--expected-version", "1", "--client-request-id="}},
		{"null event scope", `{"name":"new name","eventSubscriptions":null}`, "eventSubscriptions must be an array",
			[]string{"update", "sub-1", "--expected-version", "1"}},
		{"unknown event selection field", `{"eventSubscriptions":[{"entityKey":"visit","eventTypes":["make.record.created"],"extra":true}]}`, "unknown field",
			[]string{"update", "sub-1", "--expected-version", "1"}},
		{"create without config", "", "at least one of the flags in the group", []string{"create", "--from-stdin"}},
		{"create with both sources", `{}`, "none of the others can be", []string{"create", "--data-json", `{}`, "--from-stdin"}},
		{"update with both sources", `{}`, "none of the others can be",
			[]string{"update", "sub-1", "--expected-version", "1", "--data-json", `{"name":"new name"}`}},
		{"update without config or credential changes", "", "at least one change",
			[]string{"update", "sub-1", "--expected-version", "1"}},
		{"create inline missing scope", "", "must provide callback.url and at least one eventSubscriptions entry",
			[]string{"create", "--data-json", `{"callback":{"url":"https://receiver.example/events"}}`, "--from-stdin"}},
		{"empty inline", "", "expected a single JSON object",
			[]string{"update", "sub-1", "--expected-version", "1", "--data-json="}},
		{"inline null with credentials", "", "expected a single JSON object",
			[]string{"update", "sub-1", "--expected-version", "1", "--data-json", "null", "--from-stdin"}},
		{"inline array", "", "cannot unmarshal array",
			[]string{"update", "sub-1", "--expected-version", "1", "--data-json", `[]`}},
		{"trailing inline value", "", "expected a single JSON object",
			[]string{"update", "sub-1", "--expected-version", "1", "--data-json", `{"name":"new name"} {}`}},
		{"inline excludes credentials", "", "unknown field",
			[]string{"update", "sub-1", "--expected-version", "1", "--data-json", `{"callback":{"encryptKey":"should-not-appear"}}`}},
		{"inline null scope", "", "eventSubscriptions must be an array",
			[]string{"update", "sub-1", "--expected-version", "1", "--data-json", `{"eventSubscriptions":null}`}},
		{"inline expected version", "", "--expected-version must be a positive configVersion",
			[]string{"update", "sub-1", "--expected-version", "0", "--data-json", `{"name":"new name"}`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer srv.Close()
			root := agentCreateTestRoot(t, srv.URL)
			root.AddCommand(newEventCmd())
			root.SetIn(strings.NewReader(`{"verificationToken":"` + strings.Repeat("T", 32) + `"}`))
			args := append(append([]string{"event", "subscription"}, tt.args...), "--app", "demo")
			if tt.config != "" {
				args = append(args, "--json", eventConfigFile(t, tt.config))
			}
			root.SetArgs(args)
			err := root.Execute()
			if err == nil || calls.Load() != 0 || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "should-not-appear") {
				t.Errorf("expected a local error containing %q with no requests, got %v (requests: %d)", tt.want, err, calls.Load())
			}
		})
	}
}

func TestEventSubscriptionWriteErrorsPreserveCodesAndHideCredentials(t *testing.T) {
	token := strings.Repeat("V", 32)
	key := strings.Repeat("E", 32)
	for _, tt := range []struct {
		name, code, verb, input, config string
		status                          int
	}{
		{"secret denied", "EVENT_CALLBACK_SECRET_WRITE_FORBIDDEN", "create",
			`{"verificationToken":"` + token + `","encryptKey":"` + key + `"}`,
			`{"callback":{"url":"https://receiver.example/events"},"eventSubscriptions":[{"entityKey":"visit","eventTypes":["make.record.created"]}]}`, 403},
		{"result unknown", "EVENT_RESULT_UNKNOWN", "update", "", `{"name":"test"}`, 503},
		{"version conflict", "VERSION_CONFLICT", "update", "", `{"name":"test"}`, 409},
		{"removal confirmation", "REMOVAL_CONFIRMATION_REQUIRED", "update", "", `{"eventSubscriptions":[]}`, 409},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requestID := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if respondEventTestApp(t, w, r) {
					return
				}
				var req struct{ ClientRequestID string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				select {
				case requestID <- req.ClientRequestID:
				default:
					t.Error("unexpected second write")
				}
				w.WriteHeader(tt.status)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": tt.status, "msg": "request rejected " + tt.input,
					"data": map[string]string{"errorCode": tt.code},
				})
			}))
			defer srv.Close()
			root := agentCreateTestRoot(t, srv.URL)
			root.AddCommand(newEventCmd())
			root.SetIn(strings.NewReader(tt.input))
			args := []string{"event", "subscription", tt.verb, "--app", "demo", "--json", eventConfigFile(t, tt.config), "--output", "json"}
			if tt.verb == "create" {
				args = append(args, "--appRole", "prod", "--from-stdin")
			} else {
				args = append(args, "sub-1", "--expected-version", "1")
			}
			root.SetArgs(args)
			oldDebug := DebugMode
			DebugMode = true
			t.Cleanup(func() { DebugMode = oldDebug })
			var err error
			var out string
			debug := captureStderr(t, func() {
				out = captureStdout(t, func() { err = root.Execute() })
			})
			if err == nil || !strings.Contains(err.Error(), tt.code) || out != "" {
				t.Fatalf("expected %s on stderr, got err=%v and stdout=%q", tt.code, err, out)
			}
			if strings.Contains(err.Error()+debug, token) || strings.Contains(err.Error()+debug, key) {
				t.Error("credentials leaked through error or debug output")
			}
			if tt.name == "secret denied" && !strings.Contains(err.Error(), "secret.variable.write") {
				t.Error("missing required Secret permission hint")
			}
			select {
			case id := <-requestID:
				if id == "" || (tt.name == "result unknown" && !strings.Contains(err.Error(), id)) {
					t.Error("expected the generated client request ID in the write and its uncertain receipt")
				}
			default:
				t.Error("expected one server request")
			}
		})
	}
}

func TestEventSubscriptionGeneratedRequestIDIsReported(t *testing.T) {
	requestID := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if respondEventTestApp(t, w, r) {
			return
		}
		var body struct {
			RequestID string `json:"clientRequestId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requestID <- body.RequestID
		_, _ = io.WriteString(w, `{"code":200,"data":{"subscriptionId":"sub-1","configVersion":"2"}}`)
	}))
	defer srv.Close()
	root := agentCreateTestRoot(t, srv.URL)
	root.AddCommand(newEventCmd())
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	root.SetOut(io.Discard)
	root.SetArgs([]string{"event", "subscription", "update", "sub-1", "--app", "demo",
		"--expected-version", "1", "--json", eventConfigFile(t, `{"name":"new name"}`), "--output", "json"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-requestID:
		if id == "" || !strings.Contains(stderr.String(), id) {
			t.Error("the generated client request ID must be available in diagnostics")
		}
	default:
		t.Error("expected the update request")
	}
}
