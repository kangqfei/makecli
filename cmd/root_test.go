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
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/qfeius/makecli/internal/config"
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
