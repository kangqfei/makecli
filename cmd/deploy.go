/**
 * [INPUT]: app.yaml、本地 Git 仓库、Meta 与仓库客户端、构建任务、部署总览与配置应用 API、Cobra、context。
 * [OUTPUT]: newDeployCmd、betaRepoURL、appKeyFromDSL、assertAppRegistered、envURLFor、shortSha、与 redeploy 共用的 waitForDeployment 与等待退出码哨兵。
 * [POS]: 固定提交 SHA 推到 Beta 仓库 main，普通部署回执 Pushed 并交给后台提交配置。--status 按 HEAD 只读查询。
 *        --wait 在同一截止时间内等待构建成功和 Beta Ready，匹配构建后使用实际 Beta 键提交配置，按已保存版本确认生效。
 *        JSON 仅供 --status 使用，进度和回执写入 stderr。单次查询返回构建状态及可选 URL，帮助引导用 app info 核对 Beta。
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdhttp "net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

type gitAuthExpiryTransport struct {
	base stdhttp.RoundTripper
}

func (t *gitAuthExpiryTransport) RoundTrip(req *stdhttp.Request) (*stdhttp.Response, error) {
	if _, password, ok := req.BasicAuth(); ok && password != "" {
		if err := api.CheckTokenExpired(password, cmdNow()); err != nil {
			return nil, &api.PreSendError{Err: err}
		}
	} else if authz := strings.TrimSpace(req.Header.Get("Authorization")); len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
		if token := strings.TrimSpace(authz[7:]); token != "" {
			if err := api.CheckTokenExpired(token, cmdNow()); err != nil {
				return nil, &api.PreSendError{Err: err}
			}
		}
	}
	base := t.base
	if base == nil {
		base = stdhttp.DefaultTransport
	}
	return base.RoundTrip(req)
}

// normalizeGitTransportError 解包 go-git 未实现 Unwrap() 的 UnexpectedError/PermanentError，
// 保留发包前过期守卫产生的 api.ErrAuthFailed / *api.PreSendError，同时将远端 401 映射为 api.ErrAuthFailed 并脱敏 URL。
func normalizeGitTransportError(err error) error {
	var unexpected *plumbing.UnexpectedError
	if errors.As(err, &unexpected) && unexpected.Err != nil {
		err = unexpected.Err
	}
	var permanent *plumbing.PermanentError
	if errors.As(err, &permanent) && permanent.Err != nil {
		err = permanent.Err
	}
	sanitized := api.SanitizeTransportError(err)
	if errors.Is(err, transport.ErrAuthenticationRequired) && !errors.Is(sanitized, api.ErrAuthFailed) {
		return fmt.Errorf("%w: %w", api.ErrAuthFailed, sanitized)
	}
	return sanitized
}

func init() {
	// 禁止 go-git 在首次 /info/refs 或后续请求跟随 HTTP 重定向，并在每次携凭证出站前复核 JWT exp，
	// 防止 Basic Auth 发往其他主机或跨过到期边界继续外发（CreateRepository 后到期 / 发现与传输之间到期）。
	strictGitHTTP := githttp.NewClientWithOptions(
		&stdhttp.Client{Transport: &gitAuthExpiryTransport{base: stdhttp.DefaultTransport}},
		&githttp.ClientOptions{RedirectPolicy: githttp.NoFollowRedirects},
	)
	client.InstallProtocol("http", strictGitHTTP)
	client.InstallProtocol("https", strictGitHTTP)
}

// deploy 只推 beta：production 没有本地 push 入口，只能经 app promote 从 beta 发布——
// 「先 beta 后 production」由此成为结构约束（词汇 beta ⇄ 服务端 preview 的翻译收口在 internal/api）
const envBeta = api.EnvBeta

// deployBranch 是构建流水线 webhook 监听的固定远端分支。
// 部署只推送到此分支——分支名是服务端约定，不是用户可调旋钮。
const deployBranch = "main"

// anonymousRemote 是 go-git 临时 remote 的固定名（CreateRemoteAnonymous 约定值），
// 仅存在于内存、不写进 .git/config，用完即弃——cloneUrl 每次部署才解析，不该污染用户仓库配置。
const anonymousRemote = "anonymous"

// gitPushFunc 为包级可打桩变量，单测替换以隔离真实网络推送（本地仓库门控不打桩，跑真 go-git）
var gitPushFunc = pushHead

// errBuildFailed / errWaitTimeout 是 --wait 的语义化退出码哨兵（main 经 ExitCode 翻译为 2 / 124），
// 让 CI 与 agent 用退出码即可区分「构建失败」与「超时未完成」，无需解析文本。
var (
	errBuildFailed = errors.New("部署未成功")
	errWaitTimeout = errors.New("等待超时")
)

// buildPollInterval 是 --wait 的轮询间隔，包级变量供单测调小。
// 3s 对 CLI 已够实时；构建分钟级，更密只是徒增请求。
var buildPollInterval = 3 * time.Second

// defaultWaitTimeout 是 --wait 的缺省超时。有界等待是硬约束——无界阻塞对 CI 与
// agent 都是故障模式（agent 的工具调用有自己的超时上限，挂死比失败更贵）。
const defaultWaitTimeout = 5 * time.Minute

func newDeployCmd() *cobra.Command {
	var force bool
	var status bool
	var wait bool
	var timeout time.Duration
	var output string

	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Deploy an app to Make beta environment",
		Example: `  makecli app deploy                         # 推送到 Beta，后台等待就绪并提交运行配置
  makecli app deploy --wait                  # 等待 Beta 就绪及运行配置生效（退出码 0 成功 / 2 失败 / 124 超时）
  makecli app deploy --status                # 只查询当前 HEAD 提交的构建任务状态
  makecli app deploy --status --output json  # 以 JSON 输出当前 HEAD 提交的构建任务状态
  makecli app deploy --status --wait         # 等待当前 HEAD 提交在 Beta 就绪，不推送
  makecli app info <appKey>                  # 核对 Beta 是否为 Ready，且在线提交与当前 HEAD 一致`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// 无 --status 时 json 不合法：auto 直接落回 table（agent 跑 deploy 也该拿到推送日志，而不是报错）
			if !status && output == outputAuto {
				output = outputTable
			}
			format, err := resolveOutputFormat(output)
			if err != nil {
				return err
			}
			output = format
			if output == outputJSON && !status {
				return errors.New("--output json 需要与 --status 搭配（deploy 的推送输出会混入 stdout）")
			}
			if cmd.Flags().Changed("timeout") && !wait {
				return errors.New("--timeout 需要与 --wait 搭配")
			}
			if wait && timeout <= 0 {
				return errors.New("--timeout must be positive")
			}
			if status {
				return runDeployStatus(wait, timeout, output)
			}
			if wait {
				return runDeploy(force, timeout)
			}
			return runDeploy(force, 0)
		},
	}

	cmd.Flags().BoolVar(&force, "force", false, "force push")
	cmd.Flags().BoolVar(&status, "status", false, "show build task status for the current HEAD without pushing.\nUse 'makecli app info <appKey>' to verify Beta is Ready for the same commit.")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for Beta readiness and runtime configuration to take effect (with --status: check deployment only)")
	cmd.Flags().DurationVar(&timeout, "timeout", defaultWaitTimeout, "total time to wait for build, Beta readiness and configuration (requires --wait)")
	cmd.Flags().StringVar(&output, "output", outputAuto, outputFlagUsage+"; json requires --status")
	return cmd
}

// runDeploy 编排 Beta 部署与运行配置：读 app key → 本地 git 门控（fail-fast）→ 注册门控 → 备仓库 → 推 HEAD → 提交配置。
// 本地门控刻意在网络调用之前：脏工作树 / 无仓库 / 无提交都不该先白跑一趟仓库准备，
// 提示用户先 commit 即可，零网络往返。
func runDeploy(force bool, waitTimeout time.Duration) error {
	appKey, err := appKeyFromDSL()
	if err != nil {
		return err
	}

	// 本地先行门控：仓库须已 init、有提交、工作树干净——否则报错让用户先 commit（网络之前）
	repo, err := openRepo()
	if err != nil {
		return err
	}
	if err := assertDeployable(repo); err != nil {
		return err
	}

	// 推送与等待绑定同一提交，避免另一个进程移动 HEAD 后查到不同构建。
	head, err := repo.Head()
	if err != nil {
		return fmt.Errorf("仓库无可推送的提交: %w", err)
	}
	sha := head.Hash().String()
	cloneURL, token, err := betaRepoURL(appKey)
	if err != nil {
		return err
	}

	fmt.Printf("%-12s %s\n", "App:", appKey)
	fmt.Printf("%-12s %s\n", "Environment:", envBeta)

	fmt.Printf("Pushing %s -> %s ...\n", shortSha(sha), deployBranch)
	if err := gitPushFunc(repo, sha, cloneURL, token, force); err != nil {
		return err
	}

	fmt.Printf("Pushed '%s' to %s\n", appKey, envBeta)
	if waitTimeout > 0 {
		err := waitAndRenderBuild(appKey, sha, waitTimeout, outputTable, applyAndWait)
		if errors.Is(err, errWaitTimeout) {
			return fmt.Errorf("%w。请在同一环境重新执行 makecli app deploy --wait 以应用并确认配置", err)
		}
		return err
	}
	path, err := scheduleDeployConfiguration(appKey, sha)
	if err != nil {
		return fmt.Errorf("代码已推送，启动后台配置任务失败: %w", err)
	}
	fmt.Printf("Background configuration log: %s\n", path)
	return nil
}

// betaRepoURL 定位 app 的 beta 代码仓库地址，连同 git 传输用的 token 一并返回；deploy（push）与 clone（fetch）共用。
// 执行序：注册门控 → KeyForEnv(beta) → 幂等准备仓库 → cloneUrl。
//   - app 身份真相在 Meta Server——先确认已注册，否则只 init 过的本地工程也能推成功，
//     留下「有仓库、无 app」的孤儿状态（app list 看不到）；网络门控刻意在建仓库之前，不为不存在的 app 建孤儿仓库。
//   - beta 环境由配对中的哪个 app 承载（prod 的 beta 挂在 pairAppKey 上，beta app 就是自己），仓库也在那个 app 名下。
//   - CreateResource 幂等：组织/仓库不存在则创建，存在则复用。
//   - cloneURL 含内部组织 id 与仓库主机，是实现细节——只用于 git 传输，不向用户展示。
func betaRepoURL(appKey string) (cloneURL, token string, err error) {
	app, err := assertAppRegistered(appKey)
	if err != nil {
		return "", "", err
	}
	targetKey, err := app.KeyForEnv(envBeta)
	if err != nil {
		return "", "", err
	}
	client, token, repoServer, err := newRepoClientFromProfile()
	if err != nil {
		return "", "", err
	}
	repoInfo, err := client.CreateRepository(targetKey)
	if err != nil {
		return "", "", fmt.Errorf("准备代码仓库失败: %w", err)
	}
	cloneURL = repoInfo.CloneURL()
	if cloneURL == "" {
		return "", "", fmt.Errorf("服务端未返回 app '%s'（%s 环境）的仓库地址", targetKey, envBeta)
	}
	if err := api.ValidateGitCloneURL(cloneURL, repoServer); err != nil {
		return "", "", err
	}
	return cloneURL, token, nil
}

// runDeployStatus 查询当前 HEAD 提交的构建进度，wait=true 时继续确认 Beta 就绪。
// deploy 推的是 HEAD、构建服务以 push 的 commit sha 建任务，故本地 HEAD sha
// 即天然的任务定位键——无需让用户抄任务 ID，重跑即幂等地重新接上同一次构建。
// 工程定位与 deploy 同源（app.yaml + git 仓库门控），保证「在哪能 deploy，就在哪能查进度」。
func runDeployStatus(wait bool, timeout time.Duration, output string) error {
	appKey, err := appKeyFromDSL()
	if err != nil {
		return err
	}
	repo, err := openRepo()
	if err != nil {
		return err
	}
	head, err := repo.Head()
	if err != nil {
		return fmt.Errorf("仓库尚无提交：先 commit 并 makecli app deploy 后再查询进度")
	}
	sha := head.Hash().String()

	if wait {
		return waitAndRenderBuild(appKey, sha, timeout, output, readOnlyDeploy)
	}
	client, err := newClientFromProfile()
	if err != nil {
		return err
	}
	task, err := client.ForApp(appKey).GetBuildTask(sha, api.EnvBeta)
	if errors.Is(err, api.ErrNotFound) {
		return fmt.Errorf("commit %s 尚无构建任务：构建由 deploy 推送触发、服务端异步创建，请先 makecli app deploy 或稍后重试", shortSha(sha))
	}
	if err != nil {
		return fmt.Errorf("查询构建进度失败: %w", err)
	}
	return renderBuildResult(task, deploymentURLFor(client, appKey, task), output)
}

// deploymentURLFor 仅供单次快照取构建成功后对应环境的访问地址（与 app info 同源：部署总览接口）。
// URL 是结果装饰而非部署结论——仅 SUCCESS 才查询（失败时线上仍是旧 release，展示会误导），
// 总览查询任何失败（含从未同步的 ErrNotFound）都降级为空串，绝不影响 deploy/status 主输出。
func deploymentURLFor(client *api.Client, appKey string, task *api.BuildTask) string {
	if !task.Succeeded() {
		return ""
	}
	return envURLFor(client, appKey, task.Environment)
}

// envURLFor 取 app 指定环境的访问地址（部署总览接口）；总览查询失败或该环境从未部署返回空串。
// deploy 与 promote 共用：URL 只是结果装饰，任何失败都不影响主输出。
func envURLFor(client *api.Client, appKey, env string) string {
	overview, err := client.GetDeploymentOverview(appKey)
	if err != nil {
		return ""
	}
	if e := overview.Env(env); e != nil {
		return e.URL
	}
	return ""
}

type deployMode int

const (
	readOnlyDeploy deployMode = iota
	submitConfiguration
	applyAndWait
)

// 构建、Beta 就绪和运行配置共用截止时间。--status 只观察代码部署。
func waitAndRenderBuild(appKey, sha string, timeout time.Duration, output string, mode deployMode) error {
	client, err := newClientFromProfile()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	progress := io.Writer(os.Stdout)
	if output == outputJSON {
		progress = os.Stderr
	}
	_, _ = fmt.Fprintf(progress, "Waiting for build of %s (timeout %s) ...\n", shortSha(sha), timeout)
	task, err := waitForBuild(ctx, client.ForApp(appKey), sha, progress)
	if err != nil {
		return err
	}
	if !task.Succeeded() {
		if mode != submitConfiguration {
			_, _ = fmt.Fprintln(progress)
			if err := renderBuildResult(task, "", output); err != nil {
				return err
			}
		}
		return fmt.Errorf("%w（构建状态: %s）", errBuildFailed, task.Status)
	}

	_, _ = fmt.Fprintf(progress, "Waiting for beta to be ready (build #%d) ...\n", task.ID)
	// 公开变量 CRUD 能按角色转换主应用键，内部配置解析直接使用传入的实际应用键。
	targetKey := appKey
	if mode != readOnlyDeploy {
		app, err := client.GetAppContext(ctx, appKey)
		if ctx.Err() != nil {
			return deployTimeout(sha, "定位 Beta 配置")
		}
		if err != nil {
			return fmt.Errorf("定位 Beta 配置失败: %w", err)
		}
		targetKey, err = app.KeyForEnv(envBeta)
		if err != nil {
			return err
		}
		if app.Key != appKey || targetKey == "" || (task.AppKey != targetKey && task.AppKey != appKey) {
			return errors.New("构建与目标 Beta 配置应用不匹配")
		}
	}
	overview, err := waitForDeployment(ctx, client, targetKey, envBeta, task)
	if errors.Is(err, context.DeadlineExceeded) {
		return deployTimeout(task.CommitSha, fmt.Sprintf("等待 Beta 就绪 #%d", task.ID))
	}
	if err != nil {
		return err
	}
	if mode != readOnlyDeploy {
		_, _ = fmt.Fprintf(progress, "Applying beta runtime configuration for %s (build #%d) ...\n", targetKey, task.ID)
		if err := applyDeployConfiguration(ctx, client, targetKey, overview, mode); err != nil {
			return fmt.Errorf("代码已部署到 Beta，但未确认运行配置生效: %w", err)
		}
		if mode == submitConfiguration {
			_, _ = fmt.Fprintln(progress, "Beta runtime configuration submitted")
			return nil
		}
		_, _ = fmt.Fprintln(progress, "Beta runtime configuration applied")
	}
	_, _ = fmt.Fprintln(progress)
	if err := renderBuildResult(task, overview.Env(envBeta).URL, output); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(progress, "Deployed '%s' to %s\n", appKey, envBeta)
	return nil
}

// waitForBuild 容忍 webhook 异步建任务的窗口期，只在状态变化时显示进度。
func waitForBuild(ctx context.Context, client *api.Client, sha string, progress io.Writer) (*api.BuildTask, error) {
	lastLabel := "查询构建任务"
	for {
		task, err := client.GetBuildTaskContext(ctx, sha, api.EnvBeta)
		if ctx.Err() != nil {
			return nil, deployTimeout(sha, lastLabel)
		}
		if err != nil && !errors.Is(err, api.ErrNotFound) {
			return nil, fmt.Errorf("查询构建进度失败: %w", err)
		}
		label := "task not created yet"
		if err == nil {
			if task.CommitSha != sha || api.DisplayEnv(task.Environment) != envBeta {
				return nil, fmt.Errorf("构建任务 #%d 与目标 beta 提交 %s 不匹配", task.ID, shortSha(sha))
			}
			label = task.Status
			if task.Phase != "" {
				label += " / " + task.Phase
			}
		}
		if label != lastLabel {
			_, _ = fmt.Fprintf(progress, "  %s\n", label)
			lastLabel = label
		}
		if err == nil && task.Finished() {
			return task, nil
		}
		if err := waitBuildPoll(ctx); err != nil {
			return nil, deployTimeout(sha, lastLabel)
		}
	}
}

// waitForDeployment only accepts a release matching both the selected task and its commit.
func waitForDeployment(ctx context.Context, client *api.Client, appKey, env string, task *api.BuildTask) (*api.DeploymentOverview, error) {
	id := strconv.FormatInt(task.ID, 10)
	for {
		overview, err := client.GetDeploymentOverviewContext(ctx, appKey)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil && !errors.Is(err, api.ErrNotFound) {
			return nil, fmt.Errorf("查询 %s 部署失败: %w", env, err)
		}
		if err == nil {
			deployment := overview.Env(env)
			if deployment != nil && deployment.CommitSha == task.CommitSha && deployment.BuildTaskID == id {
				switch deployment.Status {
				case "Ready":
					return overview, nil
				case "Failed":
					return nil, fmt.Errorf("%w（%s #%s，Failed）", errBuildFailed, env, id)
				}
			}
		}
		if err := waitBuildPoll(ctx); err != nil {
			return nil, err
		}
	}
}

// 固定保存版本。即使配置接口返回 Ready，也必须验证该版本已生效。
func applyDeployConfiguration(ctx context.Context, client *api.Client, appKey string, overview *api.DeploymentOverview, mode deployMode) error {
	version, err := client.BetaRuntimeConfigurationVersion(ctx, appKey)
	if ctx.Err() != nil {
		return fmt.Errorf("%w（读取 Beta 配置版本）", errWaitTimeout)
	}
	if err != nil {
		return fmt.Errorf("读取已保存配置失败: %w", err)
	}
	status, err := client.ApplyBetaConfiguration(ctx, appKey, overview)
	if ctx.Err() != nil {
		return fmt.Errorf("%w（提交 Beta 配置）", errWaitTimeout)
	}
	if err != nil {
		return fmt.Errorf("提交配置失败: %w", err)
	}
	switch status {
	case "Ready", "Pending":
		if mode == submitConfiguration {
			return nil
		}
		return waitForConfiguration(ctx, client, overview, version)
	case "Failed":
		return fmt.Errorf("%w（配置应用失败）", errBuildFailed)
	default:
		return fmt.Errorf("无法识别配置应用回执状态 %q", status)
	}
}

// 只接受提交前读到的保存版本。部署内部的目标与生效版本相同也可能是错误的空批次。
func waitForConfiguration(ctx context.Context, client *api.Client, target *api.DeploymentOverview, version string) error {
	expected := target.Env(envBeta)
	for {
		current, err := client.GetDeploymentOverviewContext(ctx, target.AppKey)
		if ctx.Err() != nil {
			return fmt.Errorf("%w（等待 Beta 配置生效）", errWaitTimeout)
		}
		if err != nil {
			return fmt.Errorf("查询配置状态失败: %w", err)
		}
		beta := current.Env(envBeta)
		if current.TenantID != target.TenantID || current.AppKey != target.AppKey || beta == nil ||
			beta.DeploymentID != expected.DeploymentID || beta.BuildTaskID != expected.BuildTaskID || beta.CommitSha != expected.CommitSha {
			return errors.New("等待配置生效时 Beta 部署已变更")
		}
		if beta.ConfigurationStatus == "Failed" || beta.Status == "Failed" {
			return fmt.Errorf("%w（Beta 配置应用失败）", errBuildFailed)
		}
		stale := beta.ConfigurationStatus == "Applied" && beta.ConfigurationVersion == expected.AppliedConfigurationVersion &&
			beta.ConfigurationAppliedAt == expected.ConfigurationAppliedAt
		if beta.ConfigurationVersion != version && !stale {
			return errors.New("部署返回的配置版本与已保存的 Beta 配置不一致，请检查应用键或并发变更")
		}
		if beta.Status == "Ready" && beta.ConfigurationStatus == "Applied" &&
			beta.ConfigurationVersion == version && beta.AppliedConfigurationVersion == version {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w（等待 Beta 配置生效）", errWaitTimeout)
		case <-time.After(buildPollInterval):
		}
	}
}

func waitBuildPoll(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(buildPollInterval):
		return nil
	}
}

func deployTimeout(sha, label string) error {
	return fmt.Errorf("%w（%s，%s），可通过 makecli app deploy --status --wait 只读查询代码部署进度", errWaitTimeout, shortSha(sha), label)
}

// buildStatusView 是构建状态的呈现视图：BuildTask 全字段平铺 + 成功后补充的环境访问 URL。
// 嵌入让 JSON 输出与线缆对象同形，url 仅在拿到时出现（omitempty）。
type buildStatusView struct {
	*api.BuildTask
	URL string `json:"url,omitempty"`
}

// renderBuildResult 按输出格式呈现构建任务：table 平铺渲染，json 输出平铺的状态视图对象。
func renderBuildResult(task *api.BuildTask, url, output string) error {
	if output == outputJSON {
		return writeJSON(buildStatusView{BuildTask: task, URL: url})
	}
	renderBuildStatus(task, url)
	return nil
}

// renderBuildStatus 平铺渲染构建任务详情（沿用 deploy 的 %-12s key-value 约定）。
// 可选字段（版本/镜像/错误/时间/URL）无值不渲染行，成功与失败共用同一张行表——
// Error 行只在失败任务、URL 行只在成功任务上自然出现，无需按 status 分支。
func renderBuildStatus(task *api.BuildTask, url string) {
	commit := shortSha(task.CommitSha)
	if task.CommitMessage != "" {
		commit += "  " + task.CommitMessage
	}
	rows := []struct{ label, value string }{
		{"App:", task.AppKey},
		{"Environment:", api.DisplayEnv(task.Environment)},
		{"Build:", fmt.Sprintf("#%d", task.ID)},
		{"Version:", task.DeploymentVersion},
		{"Commit:", commit},
		{"Status:", task.Status},
		{"Phase:", task.Phase},
		{"Error:", formatBuildError(task)},
		{"Image:", task.Image},
		{"Created:", task.CreateTime},
		{"Started:", task.StartTime},
		{"Finished:", task.FinishTime},
		{"URL:", url},
	}
	for _, r := range rows {
		if r.value != "" {
			fmt.Printf("%-12s %s\n", r.label, r.value)
		}
	}
}

// formatBuildError 把失败任务的错误码与错误信息拼成单行；两者皆空返回空串（该行不渲染）。
func formatBuildError(task *api.BuildTask) string {
	if task.ErrorCode != "" && task.ErrorMessage != "" {
		return fmt.Sprintf("[%s] %s", task.ErrorCode, task.ErrorMessage)
	}
	return task.ErrorCode + task.ErrorMessage
}

// shortSha 取 7 位短 sha 用于展示（git 惯例），过短原样返回。
func shortSha(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// appKeyFromDSL 从工程内 apps/dsl/app.yaml 读取 app key。
// app.yaml 是 app 身份的单一真相源（create 写出、apply/diff 读回），
// deploy 据此定位部署目标——目录可随意改名而部署仓库稳定，无需 --app 旋钮。
// 文件缺失给可操作错误：要么不在 app 工程根目录，要么尚未 makecli app create。
func appKeyFromDSL() (string, error) {
	if _, err := os.Stat(appDSLPath); err != nil {
		return "", fmt.Errorf("%s not found: run deploy from the app project root (or create it with `makecli app create`)", appDSLPath)
	}
	return appKeyFromManifest(appDSLPath)
}

// appKeyFromManifest 读取指定 app.yaml 的 key 并校验格式（deploy 读工程根、clone 读目标目录，同一读法）。
func appKeyFromManifest(path string) (string, error) {
	manifest, err := loadAppManifestFromFile(path)
	if err != nil {
		return "", err
	}
	if err := validResourceKey(manifest.Key); err != nil {
		return "", fmt.Errorf("invalid app key in %s: %w", path, err)
	}
	return manifest.Key, nil
}

// assertAppRegistered 确认 appKey 已在 Meta Server 注册为 App。
// deploy 推的是代码仓库，但 app 身份的真相在 Meta Server——跳过此关，
// 一个只 `app init` 过、从未 `app create` 的 key 也能 push 成功，留下「有仓库、无 app」
// 的孤儿状态。故 push 之前先 GetApp 把关：不存在给可操作错误指引按 app.yaml 注册远端
// （-f 形式取 app.yaml 里的精确 key，不像裸 key 会误建子目录），其余错误（网络/服务端）
// 原样上抛、绝不放行。
func assertAppRegistered(appKey string) (*api.App, error) {
	client, err := newClientFromProfile()
	if err != nil {
		return nil, err
	}
	app, err := client.GetApp(appKey)
	if err != nil {
		if errors.Is(err, api.ErrNotFound) {
			return nil, fmt.Errorf("app '%s' 尚未在 Make 平台注册，请先创建: makecli app create -f %s", appKey, appDSLPath)
		}
		return nil, fmt.Errorf("校验 app 是否存在失败: %w", err)
	}
	return app, nil
}

// pushHead 把已固定的提交推送到临时 remote 的固定部署分支。
// 用匿名 remote 承载 cloneUrl（不落 .git/config）；token 走 HTTP BasicAuth(make:<token>)；
// up-to-date（远端已是该提交）视为成功，不当错误。
func pushHead(repo *git.Repository, sha, cloneURL, token string, force bool) error {
	if token != "" {
		if err := api.ValidateGitCloneURL(cloneURL, ""); err != nil {
			return fmt.Errorf("准备推送目标失败: %w", err)
		}
		if err := api.CheckTokenExpired(token, cmdNow()); err != nil {
			return fmt.Errorf("准备推送目标失败: %w", &api.PreSendError{Err: err})
		}
	}
	remote, err := repo.CreateRemoteAnonymous(&config.RemoteConfig{
		Name: anonymousRemote,
		URLs: []string{cloneURL},
	})
	if err != nil {
		return fmt.Errorf("准备推送目标失败: %w", err)
	}

	refspec := config.RefSpec(fmt.Sprintf("%s:refs/heads/%s", sha, deployBranch))
	err = remote.Push(&git.PushOptions{
		RemoteName: anonymousRemote,
		RefSpecs:   []config.RefSpec{refspec},
		Auth:       &githttp.BasicAuth{Username: "make", Password: token},
		Force:      force,
		Progress:   os.Stdout,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("git push 失败: %w", normalizeGitTransportError(err))
	}
	return nil
}
