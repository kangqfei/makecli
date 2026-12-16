/**
 * [INPUT]: 依赖 os/exec、cmd/update.go 的测试接缝，临时 HOME 与本地 release 服务
 * [OUTPUT]: 覆盖不同配置目录下的进程互斥、只读检查、锁路径异常与进程被终止后的重试
 * [POS]: 更新命令跨进程回归测试，不替换真实二进制或运行 npx
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qfeius/makecli/internal/config"
	"github.com/qfeius/makecli/internal/skillsync"
	"github.com/qfeius/makecli/internal/update"
	"github.com/spf13/cobra"
)

func isolateUpdateHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// 子进程完成模拟安装后停在 Skills 同步处，直到被父进程终止。
func TestUpdateHolder(t *testing.T) {
	dir := os.Getenv("MAKECLI_TEST_UPDATE_HOLDER_DIR")
	if dir == "" {
		return
	}
	t.Setenv(config.EnvConfigDir, dir)
	setBuildVersion(t, "1.0.0")
	t.Cleanup(mockReleaseServer(t, 0, update.Release{TagName: "v2.0.0"}))
	setApplyFunc(t, noopApply)
	syncSkillsFunc = func(context.Context, skillsync.Options) (skillsync.Result, error) {
		fmt.Println("syncing")
		select {}
	}
	if err := runUpdate(dummyCmd(), "", false, false); err != nil {
		t.Fatal(err)
	}
}

func startUpdateHolder(t *testing.T) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUpdateHolder$", "-test.timeout=30s")
	child.Env = append(os.Environ(), "MAKECLI_TEST_UPDATE_HOLDER_DIR="+t.TempDir())
	child.Stderr = os.Stderr
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if child.ProcessState == nil {
			cancel()
			_ = child.Wait()
		}
	})
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "syncing" {
		t.Fatalf("waiting for skills sync: %q, %v", line, err)
	}
	return child
}

func TestConcurrentUpdate(t *testing.T) {
	setBuildVersion(t, "1.0.0")
	t.Cleanup(mockReleaseServer(t, 0, update.Release{TagName: "v2.0.0"}))
	applied := setApplyFunc(t, noopApply)
	synced := setSyncSkillsSuccess(t)
	install := stubSkillsInstall(t, skillsync.InstallPlan{}, nil, nil, nil)
	uninstall := stubSkillsUninstall(t, skillsync.RemovePlan{}, nil, nil, nil, nil)
	child := startUpdateHolder(t)

	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
	}{
		{newUpdateCmd(), []string{}},
		{newUpdateCmd(), []string{"v2.0.0", "--force", "--skip-skills"}},
		{newSkillsUpdateCmd(), []string{}},
		{newSkillsInstallCmd(), []string{"--role", "user", "-y"}},
		{newSkillsUninstallCmd(), []string{"--all", "-y"}},
	} {
		tc.cmd.SetArgs(tc.args)
		tc.cmd.SetOut(io.Discard)
		tc.cmd.SilenceErrors = true
		err := tc.cmd.Execute()
		if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "already in progress") {
			t.Errorf("%s %v: expected busy error, got %v", tc.cmd.Name(), tc.args, err)
		}
	}

	check := newUpdateCmd()
	check.SetArgs([]string{"--check"})
	check.SetOut(io.Discard)
	if err := check.Execute(); err != nil {
		t.Errorf("--check must remain available: %v", err)
	}
	if *applied || len(*synced) != 0 || install.installCalls != 0 || uninstall.uninstallCalls != 0 || settingsRole(t) != "" {
		t.Error("contending commands changed the binary, skills or role")
	}

	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if err := runUpdate(dummyCmd(), "", false, false); err != nil {
		t.Fatalf("retry after interrupted update: %v", err)
	}
	if !*applied || len(*synced) != 1 {
		t.Fatalf("retry: apply=%v, sync=%d", *applied, len(*synced))
	}
}

// 无法打开锁文件时应保留文件系统错误，禁止无锁安装。
func TestUpdateLockOpenFailure(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	setBuildVersion(t, "1.0.0")
	t.Cleanup(mockReleaseServer(t, 0, update.Release{TagName: "v2.0.0"}))
	applied := setApplyFunc(t, noopApply)
	synced := setSyncSkillsSuccess(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".make", "update.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	err = runUpdate(dummyCmd(), "", false, false)
	if err == nil || !strings.Contains(err.Error(), "open makecli update lock") || *applied || len(*synced) != 0 {
		t.Fatalf("lock failure: err=%v, apply=%v, sync=%d", err, *applied, len(*synced))
	}
}
