/**
 * [INPUT]: --app or app.yaml, selected role, Meta pairing, Console and Build clients
 * [OUTPUT]: newRedeployCmd, build receipt or latest status, scoped status command on timeout
 * [POS]: app redeploy, no local Git or configuration writes
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */
package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

type redeployOptions struct {
	appKey, role, output string
	status, wait         bool
	timeout              time.Duration
}

func newRedeployCmd() *cobra.Command {
	var opts redeployOptions
	cmd := &cobra.Command{
		Use:   "redeploy",
		Short: "Rebuild and deploy the latest remote build source for Beta or Prod",
		Long:  "Rebuild the selected environment's most recent build, even if it failed. This starts immediately, without pushing local code or promoting Beta to Prod.",
		Example: `  makecli app redeploy --wait
  makecli app redeploy --app myapp --appRole prod --wait
  makecli app redeploy --status --output json
  makecli app redeploy --status --wait --timeout 10m`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if opts.role != api.RoleBeta && opts.role != api.RoleProd {
				return errors.New("--appRole must be beta or prod")
			}
			if cmd.Flags().Changed("timeout") && !opts.wait {
				return errors.New("--timeout requires --wait")
			}
			if opts.timeout <= 0 {
				return errors.New("--timeout must be positive")
			}
			if cmd.Flags().Changed("app") && opts.appKey == "" {
				return errors.New("--app requires an app key")
			}
			return opts.run(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&opts.appKey, "app", "", "app key (defaults to apps/dsl/app.yaml)")
	flags.StringVar(&opts.role, "appRole", api.RoleBeta, "app role: beta|prod")
	flags.BoolVar(&opts.status, "status", false, "read the latest build for this role without starting another build")
	flags.BoolVar(&opts.wait, "wait", false, "wait for the selected build and its deployment to be Ready")
	flags.DurationVar(&opts.timeout, "timeout", defaultWaitTimeout, "total time limit (requires --wait)")
	addOutputFlag(cmd, &opts.output)
	return cmd
}

func (o redeployOptions) run(ctx context.Context, out, progress io.Writer) error {
	output, err := resolveOutputFormat(o.output)
	if err != nil {
		return err
	}
	key, err := appKeyFromFlagOrManifest(o.appKey)
	if err != nil {
		return err
	}
	client, endpoint, err := profileClient()
	if err != nil {
		return err
	}
	if o.wait {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.timeout)
		defer cancel()
	}
	env := api.EnvBeta
	if o.role == api.RoleProd {
		env = api.EnvProduction
	}
	action := "Starting rebuild"
	if o.status {
		action = "Reading latest build"
	}
	_, _ = fmt.Fprintf(progress, "%s for %s (%s) ...\n", action, key, o.role)
	task, err := o.selectTask(ctx, client, key, env)
	var deployment, url string
	if err == nil && o.wait {
		_, _ = fmt.Fprintf(progress, "Waiting for %s build #%d ...\n", task.AppKey, task.ID)
		task, err = waitForRedeployBuild(ctx, client, task, o.role)
		if err == nil {
			_, _ = fmt.Fprintf(progress, "Waiting for %s deployment #%d ...\n", o.role, task.ID)
			var overview *api.DeploymentOverview
			overview, err = waitForDeployment(ctx, client, task.AppKey, env, task)
			switch {
			case err == nil:
				deployment = "Ready"
				url = overview.Env(env).URL
			case errors.Is(err, errBuildFailed):
				deployment = "Failed"
			}
		}
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w，可通过 makecli app redeploy --status --app %s --appRole %s --context %s --profile %s 查看该环境最新任务",
				errWaitTimeout, key, o.role, endpoint.context, Profile)
		} else {
			err = fmt.Errorf("redeploy %s (%s): %w", key, o.role, err)
		}
	}
	// Preserve the last verified receipt even when waiting times out.
	if task != nil {
		if writeErr := renderRedeploy(out, output, task, o.role, deployment, url); writeErr != nil {
			return errors.Join(err, writeErr)
		}
	}
	return err
}

func (o redeployOptions) selectTask(ctx context.Context, client *api.Client, key, env string) (*api.BuildTask, error) {
	app, err := client.GetAppContext(ctx, key)
	if err != nil {
		return nil, err
	}
	if app.Key != key {
		return nil, errors.New("应用信息与目标应用不匹配")
	}
	target, err := app.KeyForEnv(env)
	if err != nil {
		return nil, err
	}
	if o.status {
		return client.LatestDeploymentBuild(ctx, target, o.role)
	}
	return client.CreateRedeploy(ctx, target, o.role)
}

// Pin the selection once. Concurrent builds of the same commit must not change it.
func waitForRedeployBuild(ctx context.Context, client *api.Client, selected *api.BuildTask, role string) (*api.BuildTask, error) {
	scoped := client.ForApp(selected.AppKey)
	last := selected
	for {
		task, err := scoped.GetBuildTaskByIDContext(ctx, selected.ID)
		if err != nil {
			return last, err
		}
		if task.AppKey != selected.AppKey || !api.MatchesBuildRole(task.Environment, role) || (last.CommitSha != "" && task.CommitSha != last.CommitSha) {
			return last, fmt.Errorf("构建 #%d 与目标应用、环境或提交不匹配", selected.ID)
		}
		if task.Finished() {
			if !task.Succeeded() {
				return task, fmt.Errorf("%w（构建 #%d: %s）", errBuildFailed, task.ID, task.Status)
			}
			if task.CommitSha == "" {
				return task, fmt.Errorf("构建 #%d 缺少提交 SHA", task.ID)
			}
			return task, nil
		}
		last = task
		if err := waitBuildPoll(ctx); err != nil {
			return last, err
		}
	}
}

type redeployReceipt struct {
	AppKey           string `json:"appKey"`
	AppRole          string `json:"appRole"`
	BuildTaskID      int64  `json:"buildTaskId,string"`
	Version          string `json:"deploymentVersion,omitempty"`
	Status           string `json:"status"`
	Phase            string `json:"phase,omitempty"`
	CommitSHA        string `json:"commitSha,omitempty"`
	DeploymentStatus string `json:"deploymentStatus,omitempty"`
	URL              string `json:"url,omitempty"`
	Error            string `json:"error,omitempty"`
}

func renderRedeploy(out io.Writer, output string, task *api.BuildTask, role, deployment, url string) error {
	detail := formatBuildError(task)
	if output == outputJSON {
		return writeJSONTo(out, redeployReceipt{
			AppKey: task.AppKey, AppRole: role, BuildTaskID: task.ID,
			Version: task.DeploymentVersion, Status: task.Status, Phase: task.Phase,
			CommitSHA: task.CommitSha, DeploymentStatus: deployment, URL: url, Error: detail,
		})
	}
	for _, row := range [][2]string{
		{"App:", task.AppKey}, {"Role:", role}, {"Build:", fmt.Sprintf("#%d", task.ID)}, {"Version:", task.DeploymentVersion},
		{"Commit:", task.CommitSha}, {"Status:", task.Status}, {"Phase:", task.Phase}, {"Deployment:", deployment}, {"URL:", url}, {"Error:", detail},
	} {
		if row[1] != "" {
			if _, err := fmt.Fprintf(out, "%-12s %s\n", row[0], row[1]); err != nil {
				return err
			}
		}
	}
	return nil
}
