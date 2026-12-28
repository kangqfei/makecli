// [INPUT]: 命令参数与服务端脱敏回执。
// [OUTPUT]: 自动化声明回读的正反例。
// [POS]: 命令行边界，区分标准输出和诊断流。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestAutomationWrites(t *testing.T) {
	const baseRule = `{"key":"orders","name":"changed","type":"Make.Automation","meta":{"version":"1.0.0"},"properties":{"trigger":{"type":"Make.Trigger.Schedule","meta":{"version":"1.0.0"},"properties":{"cron":"0 9 * * *"}},"steps":[{"key":"notify","type":"Make.Action.HTTP.Request","meta":{"version":"1.0.0"},"properties":{"method":"POST","url":"https://example.com/orders","body":{"orderId":9007199254740993}}}]}}`
	for _, tc := range []struct {
		name, op, status, explicit string
		invalid, confirm, writes   bool
	}{
		{"validate only", "validate", "", "", false, false, false},
		{"create disabled", "create", "", "", false, false, true},
		{"create active with consent", "create", "", "enabled", false, true, true},
		{"invalid rule", "create", "", "", true, false, false},
		{"active change needs consent", "update", "enabled", "", false, false, false},
		{"active edit preserves status", "update", "enabled", "", false, true, true},
		{"concurrent disable", "update", "enabled", "", false, true, true},
		{"disabled edit preserves status", "update", "disabled", "", false, false, true},
		{"disable explicitly", "update", "enabled", "disabled", false, false, true},
		{"enable explicitly", "update", "disabled", "enabled", false, true, true},
	} {
		for _, input := range []string{"file", "inline"} {
			t.Run(tc.name+"/"+input, func(t *testing.T) {
				var writes int
				var validations int
				var targetApp = "sales"
				var saved map[string]any
				rule := baseRule
				if tc.explicit != "" {
					rule = strings.Replace(baseRule, "{", `{"status":"`+tc.explicit+`",`, 1)
				}
				want := map[string]any{}
				decoder := json.NewDecoder(strings.NewReader(rule))
				decoder.UseNumber()
				if err := decoder.Decode(&want); err != nil {
					t.Fatal(err)
				}
				want["appKey"], want["status"] = targetApp, "disabled"
				if tc.status != "" {
					want["status"] = tc.status
				}
				if tc.explicit != "" {
					want["status"] = tc.explicit
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var b map[string]any
					decoder := json.NewDecoder(r.Body)
					decoder.UseNumber()
					if err := decoder.Decode(&b); err != nil {
						t.Error(err)
					}
					var data any
					switch r.URL.Path {
					case "/api/make/meta/v1/app":
						data = map[string]any{"key": targetApp, "name": "Sales", "type": "Make.App"}
					case "/api/make/meta/automation/validate":
						validations++
						if !reflect.DeepEqual(want, b["automation"]) {
							t.Error("unexpected validation payload")
						}
						data = map[string]any{"valid": !tc.invalid, "diagnostics": []any{}}
					case "/api/make/meta/v1/automation":
						if b["appKey"] != targetApp {
							t.Errorf("wrong app %v", b["appKey"])
						}
						switch r.Header.Get("X-Make-Target") {
						case "MakeService.GetResource":
							if saved != nil {
								data = saved
							} else {
								data = map[string]any{"key": "orders", "type": "Make.Automation", "appKey": targetApp, "status": tc.status, "name": "before", "properties": map[string]any{}}
							}
						case "MakeService.CreateResource", "MakeService.UpdateResource":
							writes++
							if tc.op == "update" && tc.explicit == "" {
								if _, sent := b["status"]; sent {
									t.Error("implicit update must omit status")
								}
								b["status"] = tc.status
							}
							if !reflect.DeepEqual(want, b) {
								t.Error("unexpected write payload")
							}
							saved = b
							if tc.name == "concurrent disable" {
								saved["status"] = "disabled"
							}
							data = b
						default:
							t.Errorf("unexpected target")
						}
					default:
						t.Errorf("unexpected path %s", r.URL.Path)
					}
					if err := json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": data}); err != nil {
						t.Error(err)
					}
				}))
				defer server.Close()
				root := agentCreateTestRoot(t, server.URL)
				root.AddCommand(newAutomationCmd())
				var out bytes.Buffer
				root.SetOut(&out)
				root.SetErr(&out)
				f := filepath.Join(t.TempDir(), "order.yaml")
				if err := os.WriteFile(f, []byte(rule), 0600); err != nil {
					t.Fatal(err)
				}
				args := []string{"automation", tc.op}
				if tc.op == "update" {
					args = append(args, "orders")
				}
				args = append(args, "--app", targetApp, "--appRole", "prod", "--access-token", "example")
				if input == "file" {
					args = append(args, "-f", f)
				} else {
					args = append(args, "--data-json", rule)
				}
				if tc.confirm {
					args = append(args, "--confirm")
				}
				root.SetArgs(args)
				err := root.Execute()
				if tc.name == "concurrent disable" && !strings.Contains(strings.Join(strings.Fields(out.String()), ""), `"status":"disabled"`) {
					t.Errorf("expected actual status: %s", out.String())
				}
				if validations != 1 || (err == nil) != (tc.writes || tc.op == "validate") || (writes != 0) != tc.writes {
					t.Fatalf("err=%v writes=%d output=%s", err, writes, out.String())
				}
				if tc.invalid && !strings.Contains(out.String(), "diagnostics") {
					t.Error("lost validation diagnostics")
				}
			})
		}
	}
}

func TestAutomationInlineRejectsInvalidInput(t *testing.T) {
	for _, input := range []string{"", "   ", "key: orders\ntype: Make.Automation", "{}", "null", "[]", `"private-example"`, `{"amount":200000}`, `{"key":"orders","type":"Make.Entity","properties":{}}`, `{} {}`, `{"bad":"private-example",}`} {
		if _, err := decodeAutomation([]byte(input), true); err == nil || strings.Contains(err.Error(), "private-example") {
			t.Fatalf("expected rejection without disclosing values, got %v", err)
		}
	}
}

func TestAutomationInputFlagGroups(t *testing.T) {
	for _, op := range []string{"validate", "create", "update"} {
		for _, flags := range [][]string{nil, {"--file", "orders.yaml", "--data-json", "{}"}, {"--data-json", "{}"}, {"-f", "orders.json"}} {
			cmd, _, err := newAutomationCmd().Find([]string{op})
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.ParseFlags(flags); err != nil {
				t.Fatal(err)
			}
			if err := cmd.ValidateFlagGroups(); (err == nil) != (len(flags) == 2) {
				t.Errorf("%s %v: %v", op, flags, err)
			}
		}
	}
	for _, path := range [][]string{{"get"}, {"list"}, {"enable"}, {"disable"}, {"run", "list"}, {"run", "get"}} {
		cmd, _, err := newAutomationCmd().Find(path)
		if err != nil || cmd.Flags().Lookup("data-json") != nil {
			t.Fatalf("unexpected inline input flag on %v", path)
		}
	}
}

func TestAutomationDiffIgnoresOmittedServerAppID(t *testing.T) {
	var changed []string
	automationDiff("meta", map[string]any{"appID": "160", "version": "1.0.0"}, map[string]any{"version": "1.0.1"}, &changed)
	if !reflect.DeepEqual(changed, []string{"meta.version"}) {
		t.Fatal(changed)
	}
}

func TestAutomationRecoveryOverflow(t *testing.T) {
	for _, op := range []string{"retry", "replay"} {
		cmd := newAutomationCmd()
		cmd.SetArgs([]string{"run", op, "9223372036854775808", "--request-id", "safe-1234", "--confirm"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "run ID") {
			t.Errorf("%s: expected invalid run ID, got %v", op, err)
		}
	}
}

func TestAutomationRecoverCommands(t *testing.T) {
	for _, op := range []string{"retry", "replay"} {
		t.Run(op, func(t *testing.T) {
			var writes int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var b map[string]any
				if r.ContentLength != 0 {
					if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
						t.Errorf("decode %s: %v", r.URL.Path, err)
						return
					}
				}
				var data any
				switch r.URL.Path {
				case "/api/make/meta/v1/app":
					data = map[string]string{"key": "sales", "type": "Make.App", "name": "Sales"}
				case "/api/make/workflow/v1/automation/runtime-log/run/get":
					data = map[string]any{"recordReady": true, "run": map[string]string{"key": "orders", "appKey": "sales", "runId": "123", "status": "FAILED", "triggerSource": "MANUAL"}}
				case "/api/make/workflow/v1/automation/run/retry":
					writes++
					if op != "retry" || b["runId"] != "123" || b["retryRequestId"] != "request-123" || b["confirmUncertainOutcome"] != false {
						t.Error(b)
					}
					data = map[string]string{"runId": "123", "retryId": "789"}
				case "/api/make/workflow/v1/automation/trigger":
					writes++
					if op != "replay" || b["key"] != "orders" || b["replayOfRunId"] != "123" || b["idempotencyKey"] != "request-123" || b["triggerSource"] != "REPLAY" {
						t.Error(b)
					}
					data = map[string]string{"runId": "456"}
				default:
					t.Error(r.URL.Path)
				}
				if writes > 1 {
					_, _ = w.Write([]byte(`{"code":40000002,"msg":"task disabled"}`))
					return
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": data}); err != nil {
					t.Errorf("encode %s: %v", r.URL.Path, err)
				}
			}))
			defer server.Close()
			for i, confirm := range []bool{false, true, true} {
				root := agentCreateTestRoot(t, server.URL)
				root.AddCommand(newAutomationCmd())
				args := []string{"automation", "run", op, "123", "--app", "sales", "--appRole", "prod", "--request-id", "request-123", "--access-token", "example"}
				if confirm {
					args = append(args, "--confirm")
				}
				root.SetArgs(args)
				if err := root.Execute(); i == 2 {
					if err == nil || !strings.Contains(err.Error(), "task disabled") || strings.Contains(err.Error(), "reuse --request-id") {
						t.Fatalf("unexpected rejection: %v", err)
					}
				} else if (err == nil) != confirm {
					t.Fatalf("confirm=%v err=%v", confirm, err)
				}
			}
			if writes != 2 {
				t.Fatal(writes)
			}
		})
	}
}

func TestAutomationRejectsScopeMismatchBeforeWrite(t *testing.T) {
	for _, tc := range []struct {
		name, fileFields string
		args             []string
	}{
		{"different app", "appKey: another", []string{"create"}},
		{"different rule", "", []string{"update", "different"}},
		{"implicit activation", "status: enabled", []string{"create"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/make/meta/v1/app" {
					t.Errorf("unexpected request %s", r.URL.Path)
				}
				_, _ = w.Write([]byte(`{"code":200,"data":{"key":"sales"}}`))
			}))
			defer srv.Close()
			root := agentCreateTestRoot(t, srv.URL)
			root.AddCommand(newAutomationCmd())
			f := filepath.Join(t.TempDir(), "orders.yaml")
			if err := os.WriteFile(f, []byte("type: Make.Automation\nkey: orders\nproperties: {}\n"+tc.fileFields), 0600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"automation"}, tc.args...)
			root.SetArgs(append(args, "--app", "sales", "--appRole", "prod", "-f", f))
			if err := root.Execute(); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
}

func TestAutomationDiffDoesNotDiscloseValues(t *testing.T) {
	before := map[string]any{"steps": []any{map[string]any{"body": map[string]any{"old": "private-value"}}}}
	after := map[string]any{"steps": []any{map[string]any{"body": map[string]any{"new": "another-private-value"}}}}
	var paths []string
	automationDiff("", before, after, &paths)
	got := strings.Join(paths, " ")
	if len(paths) != 2 || !strings.Contains(got, "steps[0].body.old") || !strings.Contains(got, "steps[0].body.new") {
		t.Errorf("unexpected change paths: %s", got)
	}
}

func TestAutomationUpdateVerifiesReadback(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		ok           bool
	}{
		{"server defaults", `"name":"new","meta":{"appID":"9"},"properties":{"trigger":{"type":"Make.Trigger.Schedule","properties":{"timezone":"Asia/Shanghai","cron":"0 8 * * *"}}}`, true},
		{"stale name", `"name":"old","properties":{"trigger":{"type":"Make.Trigger.Schedule","properties":{"cron":"0 8 * * *"}}}`, false},
		{"stale nested field", `"name":"new","properties":{"trigger":{"type":"Make.Trigger.Schedule","properties":{"cron":"0 7 * * *"}}}`, false},
		{"server retained omitted field", `"name":"new","properties":{"description":"private-old","trigger":{"type":"Make.Trigger.Schedule","properties":{"cron":"0 8 * * *"}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/make/meta/v1/app":
					_, _ = fmt.Fprint(w, `{"code":200,"data":{"key":"sales"}}`)
				case strings.HasSuffix(r.URL.Path, "/validate"):
					_, _ = fmt.Fprint(w, `{"code":200,"data":{"valid":true}}`)
				case r.Header.Get("X-Make-Target") == "MakeService.UpdateResource":
					writes++
					_, _ = fmt.Fprint(w, `{"code":200}`)
				default:
					fields := tc.result
					if writes == 0 {
						fields = `"name":"old","meta":{"appID":"9"},"properties":{"description":"private-old","trigger":{"type":"Make.Trigger.Schedule","properties":{"cron":"0 7 * * *","timezone":"Asia/Shanghai"}}}`
					}
					_, _ = fmt.Fprintf(w, `{"code":200,"data":{"appKey":"sales","key":"orders","status":"disabled",%s}}`, fields)
				}
			}))
			defer srv.Close()
			file := filepath.Join(t.TempDir(), "orders.json")
			if err := os.WriteFile(file, []byte(`{"type":"Make.Automation","key":"orders","name":"new","properties":{"trigger":{"type":"Make.Trigger.Schedule","properties":{"cron":"0 8 * * *"}}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			root := agentCreateTestRoot(t, srv.URL)
			root.AddCommand(newAutomationCmd())
			root.SetArgs([]string{"automation", "update", "orders", "--app", "sales", "--appRole", "prod", "-f", file})
			err := root.Execute()
			if writes != 1 || (err == nil) != tc.ok || (err != nil && (!strings.Contains(err.Error(), "not confirmed") || strings.Contains(err.Error(), "private-old"))) {
				t.Fatalf("writes=%d, err=%v", writes, err)
			}
		})
	}
}

func TestAutomationReadbackMatchesOrderedSteps(t *testing.T) {
	steps := func(keys ...string) map[string]any {
		list := make([]any, len(keys))
		for i, key := range keys {
			list[i] = map[string]any{"key": key}
		}
		return map[string]any{"properties": map[string]any{"steps": list}}
	}
	want := steps("check", "notify")
	for _, got := range []map[string]any{steps("notify", "check"), steps("check"), steps("check", "notify", "extra")} {
		if confirmAutomationFields(want, got, new([]string)) {
			t.Fatal("confirmed a different step sequence")
		}
	}
	if !confirmAutomationFields(want, steps("check", "notify"), new([]string)) {
		t.Fatal("expected matching step sequence")
	}
}

func TestAutomationHTTPBodyReadback(t *testing.T) {
	def := func(props map[string]any, nested bool) map[string]any {
		step := map[string]any{"key": "notify", "type": "Make.Action.HTTP.Request", "properties": props}
		if nested {
			step = map[string]any{"key": "check", "type": "Make.Action.Control.If", "properties": map[string]any{"then": []any{step}}}
		}
		return map[string]any{"properties": map[string]any{"steps": []any{step}}}
	}
	for _, tc := range []struct {
		name      string
		want, got string
		ok        bool
	}{
		{"body omitted on both sides", `{}`, `{"timeoutSeconds":30}`, true},
		{"body null vs omitted", `{"body":null}`, `{}`, false},
		{"body omitted vs null", `{}`, `{"body":null}`, false},
		{"equal explicit null", `{"body":null}`, `{"body":null}`, true},
		{"dropped null field", `{"body":{"owner":null}}`, `{"body":{}}`, false},
		{"added field inside array", `{"body":[{"id":1}]}`, `{"body":[{"id":1,"notify":true}]}`, false},
		{"different array order", `{"body":[1,2]}`, `{"body":[2,1]}`, false},
		{"different JSON type", `{"body":"1"}`, `{"body":1}`, false},
		{"same JSON reordered keys", `{"body":{"owner":null,"id":9007199254740993}}`, `{"body":{"id":9007199254740993,"owner":null},"timeoutSeconds":30}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parse := func(s string) map[string]any {
				var m map[string]any
				d := json.NewDecoder(strings.NewReader(s))
				d.UseNumber()
				if err := d.Decode(&m); err != nil {
					t.Fatal(err)
				}
				return m
			}
			for _, nested := range []bool{false, true} {
				want, got := def(parse(tc.want), nested), def(parse(tc.got), nested)
				if confirmAutomationFields(want, got, new([]string)) != tc.ok {
					t.Errorf("nested=%t: expected confirmed=%t", nested, tc.ok)
				}
			}
		})
	}
}

func TestAutomationDefaultsAndNull(t *testing.T) {
	for _, path := range []string{"trigger", "properties"} {
		def := func(p map[string]any) map[string]any { return map[string]any{"properties": map[string]any{path: p}} }
		var defaults []string
		want := def(map[string]any{"cron": "a", "x": nil})
		if !confirmAutomationFields(want, def(map[string]any{"cron": "a", "x": nil, "timezone": "UTC"}), &defaults) || strings.Join(defaults, ",") != "timezone" {
			t.Fatal(defaults)
		}
		if confirmAutomationFields(want, def(map[string]any{"cron": "a"}), &defaults) {
			t.Fatal("explicit null was dropped")
		}
	}
}
