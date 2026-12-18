/**
 * [INPUT]: 依赖 cmd 包内 commandName / Execute / ExitCode、os/exec、github.com/spf13/cobra
 * [OUTPUT]: 覆盖顶级命令解析、未知子命令的退出码与输出、命令组帮助和默认行为
 * [POS]: cmd 模块 root.go 的配套测试
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"bytes"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/qfeius/makecli/internal/build"
	"github.com/qfeius/makecli/internal/config"
	"github.com/qfeius/makecli/internal/update"
	"github.com/spf13/cobra"
)

func TestCommandName(t *testing.T) {
	root := &cobra.Command{Use: "makecli"}
	version := &cobra.Command{Use: "version"}
	version.AddCommand(&cobra.Command{Use: "list"})
	app := &cobra.Command{Use: "app"}
	app.AddCommand(&cobra.Command{Use: "create"})
	root.AddCommand(version, app, &cobra.Command{Use: "update"})

	cases := []struct {
		args []string
		want string
	}{
		{[]string{"version"}, "version"},
		{[]string{"version", "list"}, "version"},
		{[]string{"update"}, "update"},
		{[]string{"app", "create", "foo"}, "app"},
		{[]string{}, ""},
		{[]string{"nonsense"}, ""},
	}
	for _, c := range cases {
		if got := commandName(root, c.args); got != c.want {
			t.Errorf("commandName(%v) = %q, want %q", c.args, got, c.want)
		}
	}
}

// 在独立进程中走 main 的命令注册和退出路径，分别捕获两个输出流。
func TestCommandGroupProcess(t *testing.T) {
	if os.Getenv("MAKECLI_TEST_COMMAND_GROUP") != "1" {
		return
	}
	if apiURL := os.Getenv("MAKECLI_TEST_UPDATE_API"); apiURL != "" {
		build.Version = "1.2.3"
		update.SetAPIBaseURLForTest(apiURL)
	}
	os.Args = append([]string{"makecli"}, flag.Args()...)
	os.Exit(ExitCode(Execute("1.2.3", "")))
}

func runCommandGroup(t *testing.T, args string) (int, string, string) {
	t.Helper()
	argv := append([]string{"-test.run=^TestCommandGroupProcess$", "--"}, strings.Fields(args)...)
	child := exec.CommandContext(t.Context(), os.Args[0], argv...)
	child.Env = append(os.Environ(), "MAKECLI_TEST_COMMAND_GROUP=1", "MAKE_CLI_UPDATE_NOTIFIER=false", config.EnvConfigDir+"="+t.TempDir())
	var stdout, stderr bytes.Buffer
	child.Stdout, child.Stderr = &stdout, &stderr
	if err := child.Run(); err != nil && child.ProcessState == nil {
		t.Fatal(err)
	}
	return child.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

func TestUnknownSubcommand(t *testing.T) {
	for _, tc := range []struct{ args, group, unknown string }{
		{"app foo", "app", "foo"},
		{"app variable foo", "app variable", "foo"},
		{"automation run unknown-op 6819 --app Demo --appRole beta --output json --context test --profile demo", "automation run", "unknown-op"},
		{"--profile demo automation --app Demo run --output json foo", "automation run", "foo"},
		{"record foo", "record", "foo"},
		{"version foo", "version", "foo"},
		{"configure foo --sample", "configure", "foo"},
		{"completion foo", "completion", "foo"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			code, out, diag := runCommandGroup(t, tc.args)
			want := fmt.Sprintf("error: unknown command %q for %q\n\nRun 'makecli %s --help' for usage\n", tc.unknown, "makecli "+tc.group, tc.group)
			if code != 1 || out != "" || diag != want {
				t.Fatalf("exit=%d stdout=%q stderr=%q, want exit 1, empty stdout and %q", code, out, diag, want)
			}
		})
	}
}

func TestCommandGroupDefaults(t *testing.T) {
	for _, tc := range []struct{ args, want string }{
		{"app", "Manage apps"},
		{"automation run --help", "Look up existing execution records"},
		{"record", "Manage records in an entity"},
		{"version", "makecli version 1.2.3"},
		{"configure --sample", "[settings]"},
		{"context show --context test", "test"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			code, out, diag := runCommandGroup(t, tc.args)
			if code != 0 || !strings.Contains(out, tc.want) || diag != "" {
				t.Fatalf("exit=%d stdout=%q stderr=%q, want exit 0 and %q on stdout", code, out, diag, tc.want)
			}
		})
	}
}

func TestRootExecuteAgentNotifierLifecycle(t *testing.T) {
	var updateHits atomic.Int32
	updateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		updateHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9","html_url":"https://example.invalid/releases/v9.9.9"}`))
	}))
	defer updateSrv.Close()

	var apiHits atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":[],"pagination":{"page":1,"size":20,"total":0}}`))
	}))
	defer apiSrv.Close()

	runRoot := func(t *testing.T, args ...string) (int, string, string) {
		t.Helper()
		argv := append([]string{"-test.run=^TestCommandGroupProcess$", "--"}, args...)
		child := exec.CommandContext(t.Context(), os.Args[0], argv...)
		// 清除 CI 环境变量以启用真实 notifier.Start 路径，但将更新检查指向本地 httptest 服务。
		env := make([]string, 0, len(os.Environ())+5)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "CI=") || strings.HasPrefix(kv, "MAKE_CLI_UPDATE_NOTIFIER=") || strings.HasPrefix(kv, config.EnvConfigDir+"=") {
				continue
			}
			env = append(env, kv)
		}
		env = append(env,
			"MAKECLI_TEST_COMMAND_GROUP=1",
			"MAKECLI_TEST_UPDATE_API="+updateSrv.URL,
			"MAKE_CLI_UPDATE_NOTIFIER=true",
			config.EnvConfigDir+"="+t.TempDir(),
		)
		child.Env = env
		var stdout, stderr bytes.Buffer
		child.Stdout, child.Stderr = &stdout, &stderr
		if err := child.Run(); err != nil && child.ProcessState == nil {
			t.Fatal(err)
		}
		return child.ProcessState.ExitCode(), stdout.String(), stderr.String()
	}

	t.Run("invalid agent inputs trigger zero API and zero update notifier requests via Execute", func(t *testing.T) {
		for _, args := range [][]string{
			{"--meta-server-url", apiSrv.URL, "--access-token", "tok-test", "agent", "create", "demo", "--app", "shop", "--model", "small", "--prompt", "Bearer CANARY987654"},
			{"--meta-server-url", apiSrv.URL, "--access-token", "tok-test", "agent", "list", "--app", "shop", "--appRole", "prod", "--page", "0"},
			{"--meta-server-url", apiSrv.URL, "--access-token", "tok-test", "agent", "model", "list", "--page", "0"},
		} {
			updateHits.Store(0)
			apiHits.Store(0)
			code, _, diag := runRoot(t, args...)
			if code == 0 {
				t.Fatalf("args %v: expected non-zero exit code", args)
			}
			if apiHits.Load() != 0 || updateHits.Load() != 0 {
				t.Fatalf("args %v: expected 0 API and 0 update hits, got api=%d update=%d stderr=%q", args, apiHits.Load(), updateHits.Load(), diag)
			}
			if strings.Contains(diag, "CANARY987654") {
				t.Fatalf("args %v: leaked canary to stderr: %s", args, diag)
			}
		}
	})

	t.Run("valid agent model list and agent list each start notifier once via Execute", func(t *testing.T) {
		for _, args := range [][]string{
			{"--meta-server-url", apiSrv.URL, "--access-token", "tok-test", "agent", "model", "list", "--output", "json"},
			{"--meta-server-url", apiSrv.URL, "--access-token", "tok-test", "agent", "list", "--app", "shop", "--output", "json"},
		} {
			updateHits.Store(0)
			apiHits.Store(0)
			code, out, diag := runRoot(t, args...)
			if code != 0 {
				t.Fatalf("args %v failed: exit=%d stdout=%q stderr=%q", args, code, out, diag)
			}
			if updateHits.Load() != 1 {
				t.Fatalf("args %v: expected exactly 1 update notifier request, got %d (out=%s)", args, updateHits.Load(), out)
			}
			if !strings.Contains(out, `"_notice"`) || !strings.Contains(out, `"9.9.9"`) {
				t.Fatalf("args %v: expected _notice.update in JSON output, got %s", args, out)
			}
		}
	})
}
