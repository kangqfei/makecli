/**
 * [INPUT]: 已推送的应用与 SHA、当前 CLI 选项、匿名管道及临时日志。
 * [OUTPUT]: scheduleDeployConfiguration 和隐藏的 __deploy-config 子命令。
 * [POS]: 普通 deploy 的一次性后台任务，仅接续构建查询和配置提交，不执行 Git 操作。
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"

	"github.com/spf13/cobra"
)

// 仅通过匿名管道传递覆盖参数。子进程继续使用标准 profile 解析和凭证来源校验。
type deployJob struct {
	AppKey, SHA                                  string
	Profile, Context, MetaServerURL, AccessToken string
}

var scheduleDeployConfiguration = func(appKey, sha string) (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	return startDeployWorker(exec.Command(executable, "app", "__deploy-config"), appKey, sha)
}

func startDeployWorker(child *exec.Cmd, appKey, sha string) (string, error) {
	name, _, err := resolveContext()
	if err != nil {
		return "", err
	}
	job := deployJob{AppKey: appKey, SHA: sha, Profile: Profile, Context: name, MetaServerURL: MetaServerURL, AccessToken: AccessToken}
	input, writer, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer func() { _ = writer.Close() }()
	log, err := os.CreateTemp("", "makecli-deploy-*.log")
	if err != nil {
		_ = input.Close()
		return "", err
	}
	defer func() { _ = log.Close() }()
	child.Stdin, child.Stdout = input, log
	child.SysProcAttr = deployProcessAttrs()
	err = child.Start()
	_ = input.Close() // 父进程不保留读端，子进程提前退出时写入能及时失败。
	if err != nil {
		_ = os.Remove(log.Name())
		return "", err
	}
	// 同步写完任务再让父进程退出，避免 exec.Cmd 的异步 stdin 复制中途终止。
	if err := json.NewEncoder(writer).Encode(job); err != nil {
		_ = child.Process.Kill()
		_ = child.Wait()
		_ = os.Remove(log.Name())
		return "", err
	}
	if err := child.Process.Release(); err != nil {
		return "", err
	}
	return log.Name(), nil
}

func newDeployWorkerCmd() *cobra.Command {
	return &cobra.Command{
		Use: "__deploy-config", Hidden: true, Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var job deployJob
			if err := json.NewDecoder(cmd.InOrStdin()).Decode(&job); err != nil || validResourceKey(job.AppKey) != nil || !fullCommitSHA.MatchString(job.SHA) {
				return fmt.Errorf("无效的后台部署任务")
			}
			Profile, Context, MetaServerURL, AccessToken = job.Profile, job.Context, job.MetaServerURL, job.AccessToken
			fmt.Printf("Beta configuration for %s (%s)\n", job.AppKey, shortSha(job.SHA))
			if err := waitAndRenderBuild(job.AppKey, job.SHA, defaultWaitTimeout, outputTable, submitConfiguration); err != nil {
				// 后台日志不记录服务端原始错误、提交信息或凭证。
				fmt.Printf("Background configuration failed (exit %d). Retry with makecli app deploy --wait.\n", ExitCode(err))
				return err
			}
			return nil
		},
	}
}
