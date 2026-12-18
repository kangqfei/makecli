/**
 * [INPUT]: Cobra app command, local HTTP fixtures and project manifests
 * [OUTPUT]: app redeploy wire contracts and timeout hints for the original context and profile
 * [POS]: Verify target selection, read-only status and task-bound waits without Git
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */
package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func executeRedeploy(args ...string) (string, error) {
	cmd := newAppCmd()
	var out, logs bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&logs)
	cmd.SetArgs(append([]string{"redeploy"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func setupRedeploy(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	stubPollInterval(t)
	setupDeployLogsTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("X-Make-Source") != "cli" {
			t.Errorf("invalid request %s %s", r.Method, r.URL)
		}
		if r.URL.Path == "/api/make/meta/v1/app" {
			if r.Header.Get("X-Make-App-Key") != "shop" {
				t.Errorf("wrong project key")
			}
			_, _ = fmt.Fprint(w, `{"code":200,"data":{"key":"shop","meta":{"appRole":"prod","pairAppKey":"shop_beta_"}}}`)
			return
		}
		handler(w, r)
	})
}

func TestRedeployCreate(t *testing.T) {
	for _, role := range []string{"beta", "prod"} {
		t.Run(role, func(t *testing.T) {
			key := "shop_beta_"
			if role == "prod" {
				key = "shop"
			}
			calls := 0
			setupRedeploy(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				var body map[string]string
				if r.URL.RequestURI() != "/api/make/console/v1/deployment/build" || r.Header.Get("X-Make-App-Key") != key ||
					json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 2 || body["appKey"] != key || body["deploymentTarget"] != role {
					t.Errorf("unexpected create %s %v", r.URL, body)
				}
				_, _ = fmt.Fprint(w, `{"code":200,"data":{"buildTaskId":"123456789012345678","deploymentVersion":"v2","status":"PENDING"}}`)
			})
			args := []string{"--output", "json"}
			if role == "beta" {
				enterAppDir(t, "shop")
			} else {
				enterAppDir(t, "another")
				args = append(args, "--app", "shop", "--appRole", "prod")
			}
			out, err := executeRedeploy(args...)
			if err != nil || calls != 1 || !json.Valid([]byte(out)) || !strings.Contains(out, `"buildTaskId": "123456789012345678"`) || !strings.Contains(out, "PENDING") || !strings.Contains(out, "v2") {
				t.Fatalf("calls=%d output=%s err=%v", calls, out, err)
			}
		})
	}
}

func TestRedeployLatest(t *testing.T) {
	for _, wait := range []bool{false, true} {
		t.Run(fmt.Sprint(wait), func(t *testing.T) {
			lists, builds, overviews := 0, 0, 0
			setupRedeploy(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Make-App-Key") != "shop" {
					t.Errorf("wrong app")
				}
				switch r.URL.Path {
				case "/api/make/console/v1/deployment":
					lists++
					var body struct {
						AppKey           string
						PageNo, PageSize int
						Filter           struct{ Expression string }
					}
					if json.NewDecoder(r.Body).Decode(&body) != nil || body.AppKey != "shop" || body.PageNo != 1 || body.PageSize != 1 || body.Filter.Expression != `environment == "prod"` {
						t.Errorf("filter %+v", body)
					}
					_, _ = fmt.Fprint(w, `{"code":200,"data":{"buildTasks":{"items":[{"buildTaskId":42,"environment":"prod","status":"RUNNING","commitSha":"abc"}]}}}`)
				case "/api/make/build/v1/build":
					builds++
					var body map[string]string
					if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["id"] != "42" {
						t.Errorf("expected ID 42: %v", body)
					}
					_, _ = fmt.Fprint(w, `{"code":200,"data":{"id":42,"environment":"prod","appKey":"shop","status":"SUCCESS","commitSha":"abc"}}`)
				case "/api/make/deployment/v1/deployment/overview":
					overviews++
					id, sha := "42", "abc"
					switch overviews {
					case 1:
						id = "41"
					case 2:
						sha = "def"
					}
					_, _ = fmt.Fprintf(w, `{"code":200,"data":{"appKey":"shop","production":{"status":"Ready","buildTaskID":"%s","commitSha":"%s","url":"https://shop.example"}}}`, id, sha)
				default:
					t.Errorf("unexpected write or query: %s", r.URL)
					http.Error(w, "unexpected", 400)
				}
			})
			args := []string{"--app", "shop", "--appRole", "prod", "--status", "--output", "table"}
			if wait {
				args = append(args, "--wait", "--timeout", "1s")
			}
			out, err := executeRedeploy(args...)
			if err != nil || lists != 1 || !strings.Contains(out, "42") {
				t.Fatalf("lists=%d out=%s err=%v", lists, out, err)
			}
			if wait && (builds != 1 || overviews != 3 || !strings.Contains(out, "https://shop.example")) {
				t.Fatalf("builds=%d overviews=%d out=%s", builds, overviews, out)
			}
			if !wait && (builds != 0 || overviews != 0 || !strings.Contains(out, "RUNNING")) {
				t.Fatalf("unexpected snapshot: %s", out)
			}
		})
	}
}

func TestRedeployWait(t *testing.T) {
	for _, tc := range []struct {
		status, app, role, deploy string
		exit                      int
	}{
		{"SUCCESS", "shop_beta_", "beta", "Ready", 0},
		{"FAILED", "shop_beta_", "beta", "", 2},
		{"CANCELED", "shop_beta_", "beta", "", 2},
		{"SUCCESS", "shop_beta_", "beta", "Failed", 2},
		{"SUCCESS", "other", "beta", "", 1},
		{"SUCCESS", "shop_beta_", "prod", "", 1},
		{"RUNNING", "shop_beta_", "beta", "", 124},
	} {
		t.Run(tc.status+tc.app+tc.role+tc.deploy, func(t *testing.T) {
			creates := 0
			setupRedeploy(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/make/console/v1/deployment/build":
					creates++
					_, _ = fmt.Fprint(w, `{"code":200,"data":{"buildTaskId":42,"status":"PENDING"}}`)
				case "/api/make/build/v1/build":
					_, _ = fmt.Fprintf(w, `{"code":200,"data":{"id":42,"environment":"%s","appKey":"%s","status":"%s","commitSha":"abc"}}`, tc.role, tc.app, tc.status)
				case "/api/make/deployment/v1/deployment/overview":
					if tc.deploy == "" {
						t.Error("unexpected overview")
					}
					_, _ = fmt.Fprintf(w, `{"code":200,"data":{"preview":{"status":"%s","buildTaskID":"42","commitSha":"abc","url":"https://beta.example"}}}`, tc.deploy)
				default:
					t.Errorf("unexpected request: %s", r.URL)
					http.Error(w, "unexpected", 400)
				}
			})
			timeout := "1s"
			if tc.exit == 124 {
				timeout = "100ms"
			}
			out, err := executeRedeploy("--app", "shop", "--wait", "--timeout", timeout, "--output", "json")
			if creates != 1 || ExitCode(err) != tc.exit {
				t.Fatalf("creates=%d out=%s err=%v", creates, out, err)
			}
			if tc.exit == 0 && (!json.Valid([]byte(out)) || !strings.Contains(out, "https://beta.example")) {
				t.Fatalf("out=%s", out)
			}
			if tc.exit == 124 && (!json.Valid([]byte(out)) || !strings.Contains(out, `"buildTaskId": "42"`) || !strings.Contains(out, "RUNNING")) {
				t.Fatalf("missing last known build on timeout: %s", out)
			}
			if tc.exit == 124 && !strings.Contains(err.Error(), "makecli app redeploy --status --app shop --appRole beta --context dev --profile default") {
				t.Fatalf("unsafe resume: %v", err)
			}
		})
	}
}

func TestRedeployTimeoutPreservesTarget(t *testing.T) {
	for _, tc := range []struct{ name, flag, env, want string }{
		{"explicit context wins", "test", "production", "test"},
		{"context from environment", "", "dev", "dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupRedeploy(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/make/console/v1/deployment":
					_, _ = fmt.Fprint(w, `{"code":200,"data":{"buildTasks":{"items":[{"buildTaskId":42,"environment":"prod","status":"RUNNING"}]}}}`)
				case "/api/make/build/v1/build":
					_, _ = fmt.Fprint(w, `{"code":200,"data":{"id":42,"environment":"prod","appKey":"shop","status":"RUNNING"}}`)
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.Error(w, "unexpected", http.StatusBadRequest)
				}
			})
			setContextFlag(t, tc.flag)
			t.Setenv(EnvContext, tc.env)
			setProfile(t, "review-demo")
			_, err := executeRedeploy("--app", "shop", "--appRole", "prod", "--status", "--wait", "--timeout", "100ms")
			want := "makecli app redeploy --status --app shop --appRole prod --context " + tc.want + " --profile review-demo"
			if ExitCode(err) != 124 || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "test-token") {
				t.Fatalf("expected safe timeout hint %q, got %v", want, err)
			}
		})
	}
}

func TestRedeployValidation(t *testing.T) {
	setupRedeploy(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request %s", r.URL) })
	for _, args := range [][]string{{}, {"--appRole", "all", "--app", "shop"}, {"--app", "!"}, {"--app", "shop", "--timeout", "1s"}, {"--app", "shop", "--wait", "--timeout", "0s"}, {"--id", "42"}, {"--yes"}, {"shop"}} {
		_, err := executeRedeploy(args...)
		if err == nil || (len(args) == 0 && !strings.Contains(err.Error(), "--app")) {
			t.Errorf("args=%v err=%v", args, err)
		}
	}
}

func TestRedeployNoRetry(t *testing.T) {
	for _, tc := range []struct {
		body   string
		status bool
	}{
		{`{"code":403,"msg":"denied"}`, false},
		{`{"code":200,"data":{}}`, false},
		{`{"code":200,"data":{"buildTasks":{"items":[]}}}`, true},
		{`{"code":200,"data":{"buildTasks":{"items":[{"buildTaskId":42,"environment":"prod","status":"RUNNING"}]}}}`, true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			calls := 0
			setupRedeploy(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if strings.HasSuffix(r.URL.Path, "/build") == tc.status {
					t.Errorf("unexpected %s", r.URL)
				}
				_, _ = fmt.Fprint(w, tc.body)
			})
			_, err := executeRedeploy("--app", "shop", fmt.Sprintf("--status=%t", tc.status))
			if err == nil || calls != 1 {
				t.Errorf("err=%v calls=%d", err, calls)
			}
		})
	}
}
