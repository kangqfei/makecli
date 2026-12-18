/**
 * [INPUT]: Console deployment endpoints and the scoped authenticated client
 * [OUTPUT]: CreateRedeploy and LatestDeploymentBuild return a single build snapshot
 * [POS]: Same create and environment-filtered history requests as deployment management
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

const deploymentHistoryPath = "/console/v1/deployment"

// Console emits long identifiers as either decimal strings or JSON numbers.
type consoleBuild struct {
	ID                json.Number `json:"buildTaskId"`
	DeploymentVersion string      `json:"deploymentVersion"`
	Environment       string      `json:"environment"`
	Status            string      `json:"status"`
	Phase             string      `json:"phase"`
	CommitSha         string      `json:"commitSha"`
}

func (b consoleBuild) task(key, role string) (*BuildTask, error) {
	id, err := b.ID.Int64()
	if err != nil || id <= 0 || b.Status == "" {
		return nil, fmt.Errorf("无效的构建任务回执，缺少有效的任务编号或状态")
	}
	if !MatchesBuildRole(b.Environment, role) {
		return nil, fmt.Errorf("构建任务 #%d 与目标环境 %s 不匹配", id, role)
	}
	return &BuildTask{
		ID: id, AppKey: key, Environment: role, DeploymentVersion: b.DeploymentVersion,
		Status: b.Status, Phase: b.Phase, CommitSha: b.CommitSha,
	}, nil
}

// MatchesBuildRole accepts the current role and its legacy environment name.
func MatchesBuildRole(env, role string) bool {
	return (role == RoleBeta && (env == RoleBeta || env == serverEnvPreview)) ||
		(role == RoleProd && (env == RoleProd || env == EnvProduction))
}

// CreateRedeploy submits exactly once. The server selects the source commit.
func (c *Client) CreateRedeploy(ctx context.Context, key, role string) (*BuildTask, error) {
	body := map[string]string{"appKey": key, "deploymentTarget": role}
	var result struct {
		Code    int             `json:"code"`
		Message string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
	}
	if err := c.ForApp(key).requestContext(ctx, http.MethodPost, "", deploymentHistoryPath+"/build", body, &result); err != nil {
		return nil, err
	}
	if result.Code != http.StatusOK {
		return nil, fmt.Errorf("重新构建失败 [%d]: %s", result.Code, result.Message)
	}
	// Unlike history, the create receipt omits environment.
	receipt := consoleBuild{Environment: role}
	if err := json.Unmarshal(result.Data, &receipt); err != nil {
		return nil, fmt.Errorf("解析重建回执失败: %w", err)
	}
	return receipt.task(key, role)
}

// LatestDeploymentBuild reads the newest task, including pending and failed builds.
func (c *Client) LatestDeploymentBuild(ctx context.Context, key, role string) (*BuildTask, error) {
	body := map[string]any{"appKey": key, "pageNo": 1, "pageSize": 1,
		"filter": map[string]string{"expression": fmt.Sprintf("environment == %q", role)}}
	var result struct {
		Code    int    `json:"code"`
		Message string `json:"msg"`
		Data    struct {
			BuildTasks struct {
				Items []consoleBuild `json:"items"`
			} `json:"buildTasks"`
		} `json:"data"`
	}
	if err := c.ForApp(key).requestContext(ctx, http.MethodPost, "", deploymentHistoryPath, body, &result); err != nil {
		return nil, err
	}
	items := result.Data.BuildTasks.Items
	if err := checkGetResult(result.Code, result.Message, len(items) > 0); err != nil {
		return nil, fmt.Errorf("查询 %s 的 %s 最新构建失败: %w", key, role, err)
	}
	return items[0].task(key, role)
}
