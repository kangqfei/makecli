/**
 * [INPUT]: deploy.go、临时 Git 仓库与本地裸仓库、httptest 构建、部署总览与配置版本与配置应用接口。
 * [OUTPUT]: 覆盖帮助中的构建与就绪说明、推送门控、SHA 固定、Pushed 与 Deployed 时序、构建、Beta 及配置生效等待、失败退出码和 JSON 输出。
 * [POS]: cmd/deploy.go 的命令与回归测试。pushCurrentHead 同时供 clone_test.go 准备本地仓库。
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/qfeius/makecli/internal/api"
)

// pushCall 打桩 gitPushFunc：记录 runDeploy 传入的推送参数，按 err 返回。
type pushCall struct {
	cloneURL string
	token    string
	force    bool
	called   bool
	err      error
}

func (p *pushCall) install(t *testing.T) {
	t.Helper()
	oldSchedule := scheduleDeployConfiguration
	scheduleDeployConfiguration = func(appKey, sha string) (string, error) {
		if !p.called || p.err != nil || sha != headSha(t) || appKey == "" {
			t.Fatalf("background work scheduled without a matching push")
		}
		return "test.log", nil
	}
	t.Cleanup(func() { scheduleDeployConfiguration = oldSchedule })
	old := gitPushFunc
	gitPushFunc = func(_ *git.Repository, _, cloneURL, token string, force bool) error {
		p.called = true
		p.cloneURL, p.token, p.force = cloneURL, token, force
		return p.err
	}
	t.Cleanup(func() { gitPushFunc = old })
}

// enterAppDir 切到一个含 apps/dsl/app.yaml（key=<key>）的临时工程根目录。
// deploy 的 app 身份取自 DSL 文件而非目录名——临时目录名是随机的，证明 key 来自 app.yaml。
func enterAppDir(t *testing.T, key string) {
	t.Helper()
	dir := t.TempDir()
	chdir(t, dir)
	dslDir := filepath.Join(dir, "apps", "dsl")
	if err := os.MkdirAll(dslDir, 0755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("key: %s\nname: %s\ntype: Make.App\nmeta:\n  version: 1.0.0\nproperties: {}\n", key, key)
	writeTestFile(t, filepath.Join(dslDir, "app.yaml"), []byte(content))
}

// gitCommitAll 在 cwd 就地 init 仓库并提交全部文件，留下一个有 HEAD、工作树干净的可部署仓库。
func gitCommitAll(t *testing.T) {
	t.Helper()
	if _, err := initGitRepo("."); err != nil {
		t.Fatal(err)
	}
	repo, err := git.PlainOpen(".")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stageAndCommit(repo, "test commit"); err != nil {
		t.Fatal(err)
	}
}

// newMockRepoServer 启动返回双环境仓库响应的代码仓库服务 mock
func newMockRepoServer(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AppKey string `json:"appKey"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200, "msg": "repositories are ready",
			"data": map[string]any{
				"appKey": body.AppKey, "type": "Make.Code.Repository",
				"properties": map[string]any{
					"env": map[string]any{"repository": map[string]any{"cloneUrl": srv.URL + "/org/" + body.AppKey + ".git"}},
				},
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newAppExistsMeta 启动一个把 GetResource 都答成「app 已注册」的 Meta Server mock
// （data.key 非空 → GetApp 不返回 ErrNotFound），放行 deploy 的注册门控。
func newAppExistsMeta(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200, "msg": "ok",
			"data": map[string]any{"key": "myapp", "name": "myapp", "type": "Make.App",
				"meta": map[string]any{"appRole": "prod", "pairAppKey": "myapp_beta_"}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// stubMetaServer 测试期间把 Meta Server 指向给定 URL，结束自动还原
func stubMetaServer(t *testing.T, url string) {
	t.Helper()
	old := MetaServerURL
	MetaServerURL = url
	t.Cleanup(func() { MetaServerURL = old })
}

// noNetRepoServer 启动一个被调用即令测试失败的仓库服务——证明 fail-fast 在网络之前短路。
func noNetRepoServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("repository service must not be called when local git gate fails")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// setupDeployEnv 准备工程目录(app.yaml key=myapp，已 init+commit 干净) + 凭证 + repo server 指向，返回安装好的 push 桩
func setupDeployEnv(t *testing.T) *pushCall {
	t.Helper()
	enterAppDir(t, "myapp")
	t.Setenv("HOME", t.TempDir())
	saveDefaultToken(t)
	gitCommitAll(t)
	stubMetaServer(t, newAppExistsMeta(t).URL)
	t.Setenv(EnvRepoServerURL, newMockRepoServer(t).URL)
	p := &pushCall{}
	p.install(t)
	return p
}

// ---------------------------------- runDeploy 编排（真仓库门控 + 推送桩） ----------------------------------

func TestRunDeploy(t *testing.T) {
	t.Run("deploys to beta", func(t *testing.T) {
		p := setupDeployEnv(t)

		out := captureStdout(t, func() {
			if err := runDeploy(false, 0); err != nil {
				t.Errorf("runDeploy: %v", err)
			}
		})

		if !strings.HasSuffix(p.cloneURL, "/org/myapp_beta_.git") {
			t.Errorf("clone url = %q, want the beta pair app repo", p.cloneURL)
		}
		if p.force {
			t.Errorf("force=%v, want false", p.force)
		}
		if p.token == "" {
			t.Error("token should not be empty")
		}
		if !strings.Contains(out, "Pushed 'myapp' to beta") || strings.Contains(out, "Deployed") {
			t.Errorf("output missing success line: %q", out)
		}
	})

	t.Run("passes force", func(t *testing.T) {
		p := setupDeployEnv(t)

		_ = captureStdout(t, func() {
			if err := runDeploy(true, 0); err != nil {
				t.Errorf("runDeploy: %v", err)
			}
		})

		if !p.force {
			t.Errorf("force=%v, want true", p.force)
		}
	})

	t.Run("reads app key from app.yaml", func(t *testing.T) {
		// 工程目录名是随机临时名，部署 key 取自 app.yaml 的 fromdsl
		enterAppDir(t, "fromdsl")
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		gitCommitAll(t)
		stubMetaServer(t, newAppExistsMeta(t).URL)
		t.Setenv(EnvRepoServerURL, newMockRepoServer(t).URL)
		p := &pushCall{}
		p.install(t)

		out := captureStdout(t, func() {
			if err := runDeploy(false, 0); err != nil {
				t.Errorf("runDeploy: %v", err)
			}
		})

		if !p.called {
			t.Error("expected push to be called")
		}
		if !strings.Contains(out, "Pushed 'fromdsl' to beta") {
			t.Errorf("expected app key from app.yaml in output, got: %q", out)
		}
	})

	t.Run("fails when app.yaml missing", func(t *testing.T) {
		chdir(t, t.TempDir()) // 干净目录，无 apps/dsl/app.yaml

		if err := runDeploy(false, 0); err == nil {
			t.Fatal("expected error when app.yaml is missing")
		}
	})

	t.Run("fails when app.yaml has invalid key", func(t *testing.T) {
		enterAppDir(t, "_bad") // 下划线开头，validResourceKey 拒绝

		if err := runDeploy(false, 0); err == nil {
			t.Fatal("expected error for invalid key in app.yaml")
		}
	})

	t.Run("fails fast when no git repository", func(t *testing.T) {
		enterAppDir(t, "myapp") // 未 init
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		t.Setenv(EnvRepoServerURL, noNetRepoServer(t).URL)
		p := &pushCall{}
		p.install(t)

		err := runDeploy(false, 0)
		if err == nil {
			t.Fatal("expected error when no git repository")
		}
		if !strings.Contains(err.Error(), "app init") {
			t.Errorf("error should guide to `app init`, got: %v", err)
		}
		if p.called {
			t.Error("push must not run without a repository")
		}
	})

	t.Run("fails fast when nothing committed", func(t *testing.T) {
		enterAppDir(t, "myapp")
		if _, err := initGitRepo("."); err != nil { // init 但不 commit
			t.Fatal(err)
		}
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		t.Setenv(EnvRepoServerURL, noNetRepoServer(t).URL)
		p := &pushCall{}
		p.install(t)

		err := runDeploy(false, 0)
		if err == nil {
			t.Fatal("expected error when nothing committed")
		}
		if !strings.Contains(err.Error(), "commit") {
			t.Errorf("error should ask to commit, got: %v", err)
		}
		if p.called {
			t.Error("push must not run with no commits")
		}
	})

	t.Run("fails fast when working tree is dirty", func(t *testing.T) {
		enterAppDir(t, "myapp")
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		gitCommitAll(t)
		writeTestFile(t, "uncommitted.txt", []byte("dirty")) // 提交后再造未跟踪改动
		t.Setenv(EnvRepoServerURL, noNetRepoServer(t).URL)
		p := &pushCall{}
		p.install(t)

		err := runDeploy(false, 0)
		if err == nil {
			t.Fatal("expected error when working tree is dirty")
		}
		if !strings.Contains(err.Error(), "uncommitted") {
			t.Errorf("error should mention uncommitted changes, got: %v", err)
		}
		if p.called {
			t.Error("push must not run with a dirty tree")
		}
	})

	t.Run("fails without credentials", func(t *testing.T) {
		enterAppDir(t, "myapp")
		t.Setenv("HOME", t.TempDir())
		gitCommitAll(t) // 本地门控通过，才走到凭证检查
		p := &pushCall{}
		p.install(t)

		if err := runDeploy(false, 0); err == nil {
			t.Fatal("expected error for missing credentials")
		}
		if p.called {
			t.Error("push should not run without credentials")
		}
	})

	t.Run("fails when app is not registered", func(t *testing.T) {
		enterAppDir(t, "myapp")
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		gitCommitAll(t) // 本地门控通过，才走到 app 注册门控
		meta := newMockMeta(t, 200, "ok")
		t.Cleanup(meta.Close)
		stubMetaServer(t, meta.URL) // data 为空 → GetApp 返回 ErrNotFound
		t.Setenv(EnvRepoServerURL, noNetRepoServer(t).URL)
		p := &pushCall{}
		p.install(t)

		err := runDeploy(false, 0)
		if err == nil {
			t.Fatal("expected error when app is not registered")
		}
		if !strings.Contains(err.Error(), "app create") {
			t.Errorf("error should guide to `app create`, got: %v", err)
		}
		if p.called {
			t.Error("push must not run for an unregistered app")
		}
	})

	t.Run("fails when registration check errors", func(t *testing.T) {
		enterAppDir(t, "myapp")
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		gitCommitAll(t)
		meta := newMockMeta(t, 500, "meta exploded")
		t.Cleanup(meta.Close)
		stubMetaServer(t, meta.URL) // 非 not-found 错误 → 不放行，且不当作「不存在」
		t.Setenv(EnvRepoServerURL, noNetRepoServer(t).URL)
		p := &pushCall{}
		p.install(t)

		err := runDeploy(false, 0)
		if err == nil {
			t.Fatal("expected error when registration check fails")
		}
		if strings.Contains(err.Error(), "app create") {
			t.Errorf("transport/server error must not be reported as not-registered, got: %v", err)
		}
		if p.called {
			t.Error("push must not run when registration check errors")
		}
	})

	t.Run("fails on repository API error", func(t *testing.T) {
		enterAppDir(t, "myapp")
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		gitCommitAll(t)
		stubMetaServer(t, newAppExistsMeta(t).URL)
		srv := newMockMeta(t, 500, "repository could not be prepared")
		t.Cleanup(srv.Close)
		t.Setenv(EnvRepoServerURL, srv.URL)
		(&pushCall{}).install(t)

		if err := runDeploy(false, 0); err == nil {
			t.Fatal("expected error on API failure")
		}
	})

	t.Run("fails when env clone url missing", func(t *testing.T) {
		enterAppDir(t, "myapp")
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		gitCommitAll(t)
		stubMetaServer(t, newAppExistsMeta(t).URL)
		srv := newMockMeta(t, 200, "ok") // data 为空 → 无 cloneUrl
		t.Cleanup(srv.Close)
		t.Setenv(EnvRepoServerURL, srv.URL)
		(&pushCall{}).install(t)

		if err := runDeploy(false, 0); err == nil {
			t.Fatal("expected error when clone url missing")
		}
	})

	t.Run("propagates push error", func(t *testing.T) {
		p := setupDeployEnv(t)
		p.err = errors.New("push rejected")

		var err error
		_ = captureStdout(t, func() { err = runDeploy(false, 0) })
		if err == nil {
			t.Fatal("expected push error to propagate")
		}
	})
}

// TestDeployTargetsBeta 走真实 cobra 解析：裸 `app deploy` 推到 beta 配对 app 的仓库——
// deploy 没有 --env，production 只能经 app promote 从 beta 发布。
func TestDeployTargetsBeta(t *testing.T) {
	p := setupDeployEnv(t)

	cmd := newDeployCmd()
	cmd.SetArgs([]string{})
	out := captureStdout(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Errorf("bare `app deploy` should not error: %v", err)
		}
	})

	if !strings.HasSuffix(p.cloneURL, "/org/myapp_beta_.git") {
		t.Errorf("deploy target = %q, want the beta pair app repo", p.cloneURL)
	}
	if !strings.Contains(out, "Pushed 'myapp' to beta") || strings.Contains(out, "Deployed") {
		t.Errorf("output should confirm the push without claiming readiness, got: %q", out)
	}
	if !strings.Contains(out, "Background configuration log:") {
		t.Errorf("bare deploy must schedule runtime configuration: %q", out)
	}
}

// ---------------------------------- pushCurrentHead 真实 go-git（本地裸仓库做 remote） ----------------------------------

func pushCurrentHead(repo *git.Repository, cloneURL, token string, force bool) error {
	head, err := repo.Head()
	if err != nil {
		return err
	}
	return pushHead(repo, head.Hash().String(), cloneURL, token, force)
}

func TestPushCurrentHead(t *testing.T) {
	t.Run("pushes committed HEAD to main branch", func(t *testing.T) {
		work := t.TempDir()
		chdir(t, work)
		t.Setenv("HOME", t.TempDir())
		writeTestFile(t, filepath.Join(work, "code.txt"), []byte("v1"))
		gitCommitAll(t)
		bare := newBareRemote(t)

		repo, err := git.PlainOpen(work)
		if err != nil {
			t.Fatal(err)
		}
		if err := pushCurrentHead(repo, bare, "", false); err != nil {
			t.Fatalf("pushCurrentHead: %v", err)
		}

		tree := devTree(t, bare)
		if _, err := tree.File("code.txt"); err != nil {
			t.Errorf("code.txt not pushed to main: %v", err)
		}
	})

	t.Run("clean redeploy is an up-to-date no-op", func(t *testing.T) {
		work := t.TempDir()
		chdir(t, work)
		t.Setenv("HOME", t.TempDir())
		writeTestFile(t, filepath.Join(work, "code.txt"), []byte("v1"))
		gitCommitAll(t)
		bare := newBareRemote(t)
		repo, err := git.PlainOpen(work)
		if err != nil {
			t.Fatal(err)
		}

		if err := pushCurrentHead(repo, bare, "", false); err != nil {
			t.Fatalf("first push: %v", err)
		}
		// 无任何新提交，再次推送应成功（远端已是该提交 → up-to-date）
		if err := pushCurrentHead(repo, bare, "", false); err != nil {
			t.Errorf("clean redeploy should succeed, got: %v", err)
		}
	})

	t.Run("push after a new commit updates dev", func(t *testing.T) {
		work := t.TempDir()
		chdir(t, work)
		t.Setenv("HOME", t.TempDir())
		codePath := filepath.Join(work, "code.txt")
		writeTestFile(t, codePath, []byte("v1"))
		gitCommitAll(t)
		bare := newBareRemote(t)
		repo, err := git.PlainOpen(work)
		if err != nil {
			t.Fatal(err)
		}

		if err := pushCurrentHead(repo, bare, "", false); err != nil {
			t.Fatalf("first push: %v", err)
		}
		writeTestFile(t, codePath, []byte("v2")) // 用户改并提交，再推
		if _, err := stageAndCommit(repo, "v2"); err != nil {
			t.Fatal(err)
		}
		if err := pushCurrentHead(repo, bare, "", false); err != nil {
			t.Fatalf("second push: %v", err)
		}

		f, err := devTree(t, bare).File("code.txt")
		if err != nil {
			t.Fatalf("code.txt missing on dev: %v", err)
		}
		content, err := f.Contents()
		if err != nil {
			t.Fatal(err)
		}
		if content != "v2" {
			t.Errorf("dev has %q, want v2", content)
		}
	})
}

// newBareRemote 建一个临时裸仓库作为本地 push 目标（file transport，无需网络）
func newBareRemote(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if _, err := git.PlainInit(dir, true); err != nil {
		t.Fatal(err)
	}
	return dir
}

// ---------------------------------- runDeployStatus（--status 构建进度查询） ----------------------------------

// newBuildTaskMeta 启动答复构建任务详情的 Meta mock，透传 data 并记录请求供断言。
func newBuildTaskMeta(t *testing.T, data map[string]any) (srv *httptest.Server, gotPath, gotTarget *string, gotBody *map[string]any) {
	t.Helper()
	gotPath, gotTarget, gotBody = new(string), new(string), new(map[string]any)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotPath = r.URL.Path
		*gotTarget = r.Header.Get("X-Make-Target")
		_ = json.NewDecoder(r.Body).Decode(gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "msg": "success", "data": data})
	}))
	t.Cleanup(srv.Close)
	return srv, gotPath, gotTarget, gotBody
}

// headSha 取 cwd 仓库当前 HEAD 的完整 sha
func headSha(t *testing.T) string {
	t.Helper()
	repo, err := git.PlainOpen(".")
	if err != nil {
		t.Fatal(err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	return head.Hash().String()
}

func TestRunDeployStatus(t *testing.T) {
	t.Run("queries build task by current HEAD sha and renders it", func(t *testing.T) {
		enterAppDir(t, "myapp")
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		gitCommitAll(t)
		sha := headSha(t)
		srv, gotPath, gotTarget, gotBody := newBuildTaskMeta(t, map[string]any{
			"id": 582, "appKey": "myapp", "environment": "preview",
			"deploymentVersion": "deploy_myapp_20260722_004",
			"commitSha":         sha, "commitMessage": "test commit",
			"status": "RUNNING", "phase": "BUILD",
			"createTime": "2026-07-22T14:35:24+08:00",
			"startTime":  "2026-07-22T14:35:25+08:00",
		})
		stubMetaServer(t, srv.URL)

		out := captureStdout(t, func() {
			if err := runDeployStatus(false, 0, outputTable); err != nil {
				t.Errorf("runDeployStatus: %v", err)
			}
		})

		if *gotPath != "/api/make/build/v1/build" {
			t.Errorf("path = %q, want /api/make/build/v1/build", *gotPath)
		}
		if *gotTarget != "MakeService.GetResource" {
			t.Errorf("X-Make-Target = %q, want MakeService.GetResource", *gotTarget)
		}
		if (*gotBody)["commitSha"] != sha {
			t.Errorf("request commitSha = %v, want HEAD %s", (*gotBody)["commitSha"], sha)
		}
		for _, want := range []string{"App:", "myapp", "Build:", "#582", "Status:", "RUNNING", "Phase:", "BUILD", shortSha(sha)} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q, got: %q", want, out)
			}
		}
		if strings.Contains(out, "Error:") || strings.Contains(out, "Finished:") {
			t.Errorf("empty optional rows must not render, got: %q", out)
		}
	})

	t.Run("reports missing build task with deploy guidance", func(t *testing.T) {
		enterAppDir(t, "myapp")
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		gitCommitAll(t)
		srv, _, _, _ := newBuildTaskMeta(t, map[string]any{}) // 软空响应 → ErrNotFound
		stubMetaServer(t, srv.URL)

		err := runDeployStatus(false, 0, outputTable)
		if err == nil {
			t.Fatal("expected error when build task is missing")
		}
		if !strings.Contains(err.Error(), "尚无构建任务") || !strings.Contains(err.Error(), "app deploy") {
			t.Errorf("error should guide to deploy, got: %v", err)
		}
	})

	t.Run("fails when app.yaml missing", func(t *testing.T) {
		chdir(t, t.TempDir())

		if err := runDeployStatus(false, 0, outputTable); err == nil {
			t.Fatal("expected error when app.yaml is missing")
		}
	})

	t.Run("fails fast when no git repository", func(t *testing.T) {
		enterAppDir(t, "myapp") // 未 init

		err := runDeployStatus(false, 0, outputTable)
		if err == nil {
			t.Fatal("expected error when no git repository")
		}
		if !strings.Contains(err.Error(), "app init") {
			t.Errorf("error should guide to `app init`, got: %v", err)
		}
	})

	t.Run("fails fast when nothing committed", func(t *testing.T) {
		enterAppDir(t, "myapp")
		if _, err := initGitRepo("."); err != nil { // init 但不 commit
			t.Fatal(err)
		}

		err := runDeployStatus(false, 0, outputTable)
		if err == nil {
			t.Fatal("expected error when nothing committed")
		}
		if !strings.Contains(err.Error(), "commit") {
			t.Errorf("error should ask to commit first, got: %v", err)
		}
	})

	t.Run("fails without credentials", func(t *testing.T) {
		enterAppDir(t, "myapp")
		t.Setenv("HOME", t.TempDir())
		gitCommitAll(t)

		if err := runDeployStatus(false, 0, outputTable); err == nil {
			t.Fatal("expected error for missing credentials")
		}
	})
}

// TestDeployStatusFlagShortCircuitsDeploy 走真实 cobra 解析：--status 只查进度，
// 不碰仓库服务、不推送——查询是只读操作，绝不能顺手触发一次部署。
func TestDeployStatusFlagShortCircuitsDeploy(t *testing.T) {
	enterAppDir(t, "myapp")
	t.Setenv("HOME", t.TempDir())
	saveDefaultToken(t)
	gitCommitAll(t)
	srv, _, _, _ := newBuildTaskMeta(t, map[string]any{
		"id": 7, "appKey": "myapp", "environment": "preview",
		"commitSha": headSha(t), "status": "SUCCESS", "phase": "DEPLOY",
	})
	stubMetaServer(t, srv.URL)
	t.Setenv(EnvRepoServerURL, noNetRepoServer(t).URL) // --status 不得触达仓库服务
	p := &pushCall{}
	p.install(t)
	stubStdoutTerminal(t, true) // 默认 --output auto：钉成终端视角，本测试断言的是 table 渲染

	cmd := newDeployCmd()
	cmd.SetArgs([]string{"--status"})
	out := captureStdout(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Errorf("`app deploy --status` should not error: %v", err)
		}
	})

	if p.called {
		t.Error("push must not run with --status")
	}
	if !strings.Contains(out, "Status:") || !strings.Contains(out, "SUCCESS") {
		t.Errorf("output should render build status, got: %q", out)
	}
}

// ---------------------------------- --wait 阻塞等待构建终态 ----------------------------------

// stubPollInterval 把 --wait 轮询间隔调到 1ms，让等待类测试瞬时完成。
func stubPollInterval(t *testing.T) {
	t.Helper()
	old := buildPollInterval
	buildPollInterval = time.Millisecond
	t.Cleanup(func() { buildPollInterval = old })
}

// taskSnap 构造一份最小构建任务快照（--wait 轮询序列的单帧）。
func taskSnap(sha, status, phase string) map[string]any {
	return map[string]any{
		"id": 654, "appKey": "myapp", "environment": "preview",
		"commitSha": sha, "status": status, "phase": phase,
	}
}

// 双环境访问地址夹具（newBuildSeqMeta 的 overview 路由答复，URL 断言与此对照）
const (
	previewURLFixture    = "https://myapp-preview-87.dev-make.example"
	productionURLFixture = "https://myapp-production-87.make.example"
)

// newBuildSeqMeta 启动按序答复构建任务快照的 Meta mock（超出序列后重复最后一帧，模拟状态推进）；
// 部署总览路径答双环境 URL 夹具，其余路径一律答「app 已注册」放行 deploy 的注册门控。
// 返回 build 查询计数指针。
func newBuildSeqMeta(t *testing.T, seq ...map[string]any) (*httptest.Server, *int) {
	t.Helper()
	return newDeploySeqMeta(t, nil, seq...)
}

func newDeploySeqMeta(t *testing.T, overview http.HandlerFunc, seq ...map[string]any) (*httptest.Server, *int) {
	t.Helper()
	return newDeployServer(t, overview, nil, seq...)
}

func readyConfiguration(w http.ResponseWriter, _ *http.Request) {
	_, _ = fmt.Fprint(w, `{"code":200,"data":{"status":"Ready","deploymentID":"beta-id","buildTaskId":"654"}}`)
}

func newDeployServer(t *testing.T, overview, apply http.HandlerFunc, seq ...map[string]any) (*httptest.Server, *int) {
	t.Helper()
	calls := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/build/v1/build"):
			i := min(*calls, len(seq)-1)
			*calls++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "msg": "success", "data": seq[i]})
		case r.URL.Path == "/api/make/secret/v1/variable":
			var req struct {
				AppKey     string             `json:"appKey"`
				Pagination struct{ Size int } `json:"pagination"`
			}
			if apply == nil || json.NewDecoder(r.Body).Decode(&req) != nil || req.AppKey != "myapp_beta_" || req.Pagination.Size != 100 ||
				r.Header.Get("X-Make-Target") != "MakeService.ListResources" || r.URL.Query().Get("appRole") != "beta" {
				t.Error("expected a complete configuration snapshot for the physical Beta app")
			}
			_, _ = fmt.Fprint(w, `{"code":200,"configurationVersion":"new","data":[{"appKey":"myapp_beta_","key":"TEST_VARIABLE","type":"Make.Variable","properties":{"scope":"runtime"}}],"pagination":{"total":1}}`)
		case r.URL.Path == "/api/make/deployment/v1/deployment/configuration/apply":
			if apply == nil {
				t.Error("unexpected runtime configuration mutation")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.Header.Get("X-Make-App-Key") != "myapp_beta_" {
				t.Error("application must use actual Beta key")
			}
			apply(w, r)
		case strings.Contains(r.URL.Path, "/deployment/v1/deployment/overview"):
			if overview != nil {
				overview(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "success",
				"data": map[string]any{
					"appKey": r.Header.Get("X-Make-App-Key"), "tenantID": "90",
					"preview":    map[string]any{"configurationStatus": "Applied", "configurationVersion": "new", "appliedConfigurationVersion": "new", "deploymentID": "beta-id", "status": "Ready", "url": previewURLFixture, "commitSha": seq[len(seq)-1]["commitSha"], "buildTaskID": "654"},
					"production": map[string]any{"status": "Ready", "url": productionURLFixture},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "ok",
				"data": map[string]any{"key": "myapp", "name": "myapp", "type": "Make.App",
					"meta": map[string]any{"appRole": "prod", "pairAppKey": "myapp_beta_"}},
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, calls
}

func TestRunDeployStatusWait(t *testing.T) {
	// setup 进入可查询的已提交工程并调小轮询间隔，返回 HEAD sha。
	setup := func(t *testing.T) string {
		t.Helper()
		enterAppDir(t, "myapp")
		t.Setenv("HOME", t.TempDir())
		saveDefaultToken(t)
		gitCommitAll(t)
		stubPollInterval(t)
		return headSha(t)
	}

	t.Run("polls until success and renders final detail", func(t *testing.T) {
		sha := setup(t)
		srv, calls := newBuildSeqMeta(t,
			taskSnap(sha, "RUNNING", "BUILD"),
			taskSnap(sha, "RUNNING", "DEPLOY"),
			taskSnap(sha, "SUCCESS", "DEPLOY"),
		)
		stubMetaServer(t, srv.URL)

		out := captureStdout(t, func() {
			if err := runDeployStatus(true, time.Minute, outputTable); err != nil {
				t.Errorf("runDeployStatus --wait: %v", err)
			}
		})

		if *calls < 3 {
			t.Errorf("expected >=3 polls, got %d", *calls)
		}
		for _, want := range []string{"RUNNING / BUILD", "RUNNING / DEPLOY", "SUCCESS / DEPLOY", "Status:", "SUCCESS", "URL:", previewURLFixture} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q, got: %q", want, out)
			}
		}
	})

	t.Run("snapshot of production build renders production url", func(t *testing.T) {
		sha := setup(t)
		snap := taskSnap(sha, "SUCCESS", "DEPLOY")
		snap["environment"] = "production"
		srv, _ := newBuildSeqMeta(t, snap)
		stubMetaServer(t, srv.URL)

		out := captureStdout(t, func() {
			if err := runDeployStatus(false, 0, outputTable); err != nil {
				t.Errorf("runDeployStatus: %v", err)
			}
		})
		if !strings.Contains(out, productionURLFixture) {
			t.Errorf("output should carry production url, got: %q", out)
		}
		if strings.Contains(out, previewURLFixture) {
			t.Errorf("preview url must not leak into production build, got: %q", out)
		}
	})

	t.Run("snapshot overview failure degrades to no url row", func(t *testing.T) {
		sha := setup(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "/deployment/v1/deployment/overview") {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "msg": "overview exploded"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "msg": "success", "data": taskSnap(sha, "SUCCESS", "DEPLOY")})
		}))
		t.Cleanup(srv.Close)
		stubMetaServer(t, srv.URL)

		out := captureStdout(t, func() {
			if err := runDeployStatus(false, 0, outputTable); err != nil {
				t.Errorf("url is decoration, overview failure must not fail deploy result: %v", err)
			}
		})
		if strings.Contains(out, "URL:") {
			t.Errorf("URL row must not render when overview unavailable, got: %q", out)
		}
	})

	t.Run("progress prints only on state transitions", func(t *testing.T) {
		sha := setup(t)
		srv, _ := newBuildSeqMeta(t,
			taskSnap(sha, "RUNNING", "BUILD"),
			taskSnap(sha, "RUNNING", "BUILD"),
			taskSnap(sha, "RUNNING", "BUILD"),
			taskSnap(sha, "SUCCESS", "DEPLOY"),
		)
		stubMetaServer(t, srv.URL)

		out := captureStdout(t, func() {
			if err := runDeployStatus(true, time.Minute, outputTable); err != nil {
				t.Errorf("runDeployStatus --wait: %v", err)
			}
		})

		if n := strings.Count(out, "RUNNING / BUILD"); n != 1 {
			t.Errorf("transition line printed %d times, want 1: %q", n, out)
		}
	})

	t.Run("tolerates task not yet created", func(t *testing.T) {
		sha := setup(t)
		srv, _ := newBuildSeqMeta(t,
			map[string]any{}, // 软空 → ErrNotFound：push 后 webhook 尚未建任务的窗口期
			taskSnap(sha, "SUCCESS", "DEPLOY"),
		)
		stubMetaServer(t, srv.URL)

		out := captureStdout(t, func() {
			if err := runDeployStatus(true, time.Minute, outputTable); err != nil {
				t.Errorf("not-found during wait must not fail: %v", err)
			}
		})
		if !strings.Contains(out, "not created yet") {
			t.Errorf("output should mention pending task creation, got: %q", out)
		}
	})

	t.Run("failed build returns errBuildFailed with detail", func(t *testing.T) {
		sha := setup(t)
		snap := taskSnap(sha, "FAILED", "BUILD")
		snap["errorCode"], snap["errorMessage"] = "BUILD_FAILED", "npm install failed"
		srv, _ := newBuildSeqMeta(t, snap)
		stubMetaServer(t, srv.URL)

		var err error
		out := captureStdout(t, func() { err = runDeployStatus(true, time.Minute, outputTable) })
		if !errors.Is(err, errBuildFailed) {
			t.Fatalf("expected errBuildFailed, got %v", err)
		}
		if !strings.Contains(out, "[BUILD_FAILED] npm install failed") {
			t.Errorf("final detail should carry error line, got: %q", out)
		}
		if strings.Contains(out, "URL:") {
			t.Errorf("failed build must not render URL (old release still serving), got: %q", out)
		}
	})

	t.Run("canceled build is also not-success", func(t *testing.T) {
		sha := setup(t)
		srv, _ := newBuildSeqMeta(t, taskSnap(sha, "CANCELED", "BUILD"))
		stubMetaServer(t, srv.URL)

		var err error
		_ = captureStdout(t, func() { err = runDeployStatus(true, time.Minute, outputTable) })
		if !errors.Is(err, errBuildFailed) {
			t.Fatalf("expected errBuildFailed for CANCELED, got %v", err)
		}
	})

	t.Run("times out with errWaitTimeout while still running", func(t *testing.T) {
		sha := setup(t)
		srv, _ := newBuildSeqMeta(t, taskSnap(sha, "RUNNING", "BUILD"))
		stubMetaServer(t, srv.URL)

		var err error
		_ = captureStdout(t, func() { err = runDeployStatus(true, 30*time.Millisecond, outputTable) })
		if !errors.Is(err, errWaitTimeout) {
			t.Fatalf("expected errWaitTimeout, got %v", err)
		}
		if !strings.Contains(err.Error(), "--status") {
			t.Errorf("timeout error should guide to --status, got: %v", err)
		}
	})

	t.Run("query error fails wait immediately", func(t *testing.T) {
		setup(t)
		meta := newMockMeta(t, 500, "boom")
		t.Cleanup(meta.Close)
		stubMetaServer(t, meta.URL)

		var err error
		_ = captureStdout(t, func() { err = runDeployStatus(true, time.Minute, outputTable) })
		if err == nil || errors.Is(err, errWaitTimeout) || errors.Is(err, errBuildFailed) {
			t.Fatalf("expected plain query error, got %v", err)
		}
	})

	t.Run("json wait keeps stdout pure JSON with progress on stderr", func(t *testing.T) {
		sha := setup(t)
		srv, _ := newBuildSeqMeta(t,
			taskSnap(sha, "RUNNING", "BUILD"),
			taskSnap(sha, "SUCCESS", "DEPLOY"),
		)
		stubMetaServer(t, srv.URL)

		var err error
		var stdout string
		stderr := captureStderr(t, func() {
			stdout = captureStdout(t, func() { err = runDeployStatus(true, time.Minute, outputJSON) })
		})
		if err != nil {
			t.Fatalf("runDeployStatus --wait --output json: %v", err)
		}
		var view struct {
			api.BuildTask
			URL string `json:"url"`
		}
		if uerr := json.Unmarshal([]byte(stdout), &view); uerr != nil {
			t.Fatalf("stdout is not pure JSON: %v\nstdout: %q", uerr, stdout)
		}
		if view.ID != 654 || view.Status != "SUCCESS" {
			t.Errorf("unexpected task in JSON: %+v", view)
		}
		if view.URL != previewURLFixture {
			t.Errorf("json url = %q, want %q", view.URL, previewURLFixture)
		}
		if !strings.Contains(stderr, "RUNNING / BUILD") || !strings.Contains(stderr, "Deployed 'myapp' to beta") {
			t.Errorf("progress should stream to stderr, got: %q", stderr)
		}
	})
}

func TestDeployHelpDistinguishesBuildStatusFromBetaReadiness(t *testing.T) {
	root := newHelpRoot()
	root.AddCommand(newAppCmd())
	help := renderHelp(t, root, "app", "deploy")
	flags, examples, ok := strings.Cut(help, "EXAMPLES\n")
	if !ok || !strings.Contains(flags, "FLAGS\n") {
		t.Fatalf("missing FLAGS or EXAMPLES in deploy help:\n%s", help)
	}
	flags = strings.Join(strings.Fields(flags), " ")
	if !strings.Contains(flags, "--status show build task status for the current HEAD without pushing") ||
		!strings.Contains(flags, "Use 'makecli app info <appKey>' to verify Beta is Ready for the same commit") {
		t.Errorf("--status must distinguish the build task from Beta readiness:\n%s", flags)
	}
	examples = strings.Join(strings.Fields(examples), " ")
	for _, want := range []string{
		"makecli app deploy --status # 只查询当前 HEAD 提交的构建任务状态",
		"makecli app deploy --status --output json # 以 JSON 输出当前 HEAD 提交的构建任务状态",
		"makecli app deploy --status --wait # 等待当前 HEAD 提交在 Beta 就绪，不推送",
		"makecli app info <appKey> # 核对 Beta 是否为 Ready，且在线提交与当前 HEAD 一致",
	} {
		if !strings.Contains(examples, want) {
			t.Errorf("missing %q in examples:\n%s", want, examples)
		}
	}
	if strings.Contains(help, "构建/部署进度") {
		t.Error("deploy help still conflates build status with deployment progress")
	}
}

// TestDeployFlagValidation 走真实 cobra 解析：非法/无意义的旗标组合在触达任何门控之前被拒绝
// （测试目录无工程文件，校验若未先行会先撞上 app.yaml 缺失的错误文案）。
func TestDeployFlagValidation(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"output json requires status", []string{"--output", "json"}, "--status"},
		{"timeout requires wait", []string{"--timeout", "10s"}, "--wait"},
		{"non-positive timeout rejected", []string{"--wait", "--timeout", "0s"}, "positive"},
		{"unsupported output format", []string{"--status", "--output", "yaml"}, "unsupported output format"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			chdir(t, t.TempDir())
			cmd := newDeployCmd()
			cmd.SetArgs(c.args)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("args %v: want error containing %q, got %v", c.args, c.want, err)
			}
		})
	}
}

// TestDeployAutoOutputWithoutStatusFallsBackToTable：默认 --output auto 在管道下解析为 json，
// 但无 --status 时 json 不合法——auto 必须静默落回 table 而非把 agent 挡在「需要 --status」上。
// 测试目录无工程文件：校验放行后撞上的是 app.yaml 缺失，正是「没被 --status 拦住」的证据。
func TestDeployAutoOutputWithoutStatusFallsBackToTable(t *testing.T) {
	stubStdoutTerminal(t, false)
	chdir(t, t.TempDir())
	cmd := newDeployCmd()
	cmd.SetArgs([]string{})
	err := cmd.Execute()
	if err == nil || strings.Contains(err.Error(), "--status") {
		t.Fatalf("auto output must not demand --status, got %v", err)
	}
}

// TestDeployWaitAfterPush 走真实 cobra，构建成功后仍须等到目标 Beta 就绪。
func TestDeployWaitAfterPush(t *testing.T) {
	p := setupDeployEnv(t)
	stubPollInterval(t)
	sha := headSha(t)
	frames := []api.EnvDeployment{
		{Status: "Ready", CommitSha: sha[:7], BuildTaskID: "654"},
		{Status: "Ready", CommitSha: sha, BuildTaskID: "653"},
		{Status: "Pending", CommitSha: sha, BuildTaskID: "654"},
		{Status: "Ready", CommitSha: sha, BuildTaskID: "654", DeploymentID: "beta-id", URL: previewURLFixture, ConfigurationStatus: "Applied", ConfigurationVersion: "new", AppliedConfigurationVersion: "new"},
	}
	reads := 0
	srv, calls := newDeployServer(t, func(w http.ResponseWriter, _ *http.Request) {
		reads++
		if reads == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{
			"tenantID": "90", "appKey": "myapp_beta_", "preview": frames[min(reads-2, len(frames)-1)], "production": frames[len(frames)-1],
		}})
	}, readyConfiguration, map[string]any{}, taskSnap(sha, "PENDING", ""), taskSnap(sha, "SUCCESS", "DEPLOY"))
	stubMetaServer(t, srv.URL)
	cmd := newDeployCmd()
	cmd.SetArgs([]string{"--wait", "--timeout", "2s"})
	out := captureStdout(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Errorf("deploy --wait: %v", err)
		}
	})
	if !p.called || *calls != 3 || reads != 6 {
		t.Errorf("push=%t, build queries=%d, overview queries=%d", p.called, *calls, reads)
	}
	if strings.Count(out, "Deployed") != 1 {
		t.Errorf("expected one final deployment receipt: %q", out)
	}
	for _, want := range []string{"Pushed 'myapp' to beta", "Waiting for build", "task not created yet", "SUCCESS / DEPLOY", "Waiting for beta", previewURLFixture, "Deployed 'myapp' to beta"} {
		_, rest, found := strings.Cut(out, want)
		if !found {
			t.Fatalf("missing or out of order %q in %q", want, out)
		}
		out = rest
	}
}

func TestDeployWaitTracksPushedCommit(t *testing.T) {
	setupDeployEnv(t)
	sha := headSha(t)
	srv, _ := newDeployServer(t, nil, readyConfiguration, taskSnap(sha, "SUCCESS", "DEPLOY"))
	stubMetaServer(t, srv.URL)
	push := gitPushFunc
	gitPushFunc = func(repo *git.Repository, pushedSHA, url, token string, force bool) error {
		if err := push(repo, pushedSHA, url, token, force); err != nil {
			return err
		}
		writeTestFile(t, "next.txt", []byte("new local commit"))
		_, err := stageAndCommit(repo, "next")
		return err
	}
	cmd := newDeployCmd()
	cmd.SetArgs([]string{"--wait", "--timeout", "1s"})
	out := captureStdout(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	if headSha(t) == sha || !strings.Contains(out, "Waiting for build of "+shortSha(sha)) {
		t.Fatalf("did not track the pushed SHA %s: %q", sha, out)
	}
}

func TestDeployWaitRejectsUnrelatedBuild(t *testing.T) {
	for _, field := range []string{"commitSha", "environment"} {
		t.Run(field, func(t *testing.T) {
			setupDeployEnv(t)
			task := taskSnap(headSha(t), "SUCCESS", "DEPLOY")
			task[field] = "unrelated"
			srv, _ := newBuildSeqMeta(t, task)
			stubMetaServer(t, srv.URL)
			var err error
			out := captureStdout(t, func() { err = runDeployStatus(true, time.Second, outputTable) })
			if ExitCode(err) != 1 || strings.Contains(out, "Deployed") {
				t.Fatalf("unrelated task: %v, %s", err, out)
			}
		})
	}
}

func TestDeployWaitNoPrematureReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, build, beta string
		exit              int
	}{
		{"build failed", "FAILED", "", 2},
		{"build canceled", "CANCELED", "", 2},
		{"overview error", "SUCCESS", "error", 1},
		{"beta missing", "SUCCESS", "", 124},
		{"old beta", "SUCCESS", "old", 124},
		{"deployment failed", "SUCCESS", "Failed", 2},
		{"slow overview", "SUCCESS", "slow", 124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDeployEnv(t)
			sha := headSha(t)
			srv, _ := newDeploySeqMeta(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.build != "SUCCESS" {
					t.Error("queried overview for unsuccessful build")
				}
				code := 200
				var beta *api.EnvDeployment
				switch tc.beta {
				case "error":
					code = 500
				case "old":
					beta = &api.EnvDeployment{Status: "Ready", CommitSha: "older", BuildTaskID: "653"}
				case "Failed":
					beta = &api.EnvDeployment{Status: "Failed", CommitSha: sha, BuildTaskID: "654"}
				case "slow":
					_ = json.NewDecoder(r.Body).Decode(&map[string]any{})
					select {
					case <-r.Context().Done():
						return
					case <-time.After(time.Second):
						t.Error("request outlived timeout")
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "data": map[string]any{"preview": beta}})
			}, taskSnap(sha, tc.build, "BUILD"))
			stubMetaServer(t, srv.URL)
			cmd := newDeployCmd()
			cmd.SilenceErrors = true
			cmd.SetArgs([]string{"--wait", "--timeout", "150ms"})
			var err error
			out := captureStdout(t, func() { err = cmd.Execute() })
			if err != nil && tc.build == "SUCCESS" && (strings.Contains(err.Error(), "构建未成功") || strings.Contains(err.Error(), "等待构建超时")) {
				t.Errorf("successful build reported as a build error: %v", err)
			}
			if tc.exit == 124 && !strings.Contains(err.Error(), "app deploy --wait") {
				t.Errorf("timeout must explain how to retry configuration submission: %v", err)
			}
			if ExitCode(err) != tc.exit || !strings.Contains(out, "Pushed") || strings.Contains(out, "Deployed") || strings.Contains(out, "URL:") {
				t.Errorf("want exit %d and only push receipt, got %v, output %q", tc.exit, err, out)
			}
		})
	}
}

// TestDeployStatusJSONSnapshot 快照模式 --output json：stdout 是单个可解析的 BuildTask 对象。
func TestDeployStatusJSONSnapshot(t *testing.T) {
	enterAppDir(t, "myapp")
	t.Setenv("HOME", t.TempDir())
	saveDefaultToken(t)
	gitCommitAll(t)
	srv, _, _, _ := newBuildTaskMeta(t, map[string]any{
		"id": 582, "appKey": "myapp", "environment": "preview",
		"commitSha": headSha(t), "status": "RUNNING", "phase": "BUILD",
	})
	stubMetaServer(t, srv.URL)

	out := captureStdout(t, func() {
		if err := runDeployStatus(false, 0, outputJSON); err != nil {
			t.Errorf("runDeployStatus json: %v", err)
		}
	})

	var task api.BuildTask
	if err := json.Unmarshal([]byte(out), &task); err != nil {
		t.Fatalf("stdout is not pure JSON: %v\nstdout: %q", err, out)
	}
	if task.ID != 582 || task.Status != "RUNNING" || task.Phase != "BUILD" {
		t.Errorf("unexpected task in JSON: %+v", task)
	}
}

// TestDeployStatusSnapshotURL 快照模式下成功任务同样带出对应环境 URL（与 --wait 同一渲染路径）。
func TestDeployStatusSnapshotURL(t *testing.T) {
	enterAppDir(t, "myapp")
	t.Setenv("HOME", t.TempDir())
	saveDefaultToken(t)
	gitCommitAll(t)
	srv, _ := newBuildSeqMeta(t, taskSnap(headSha(t), "SUCCESS", "DEPLOY"))
	stubMetaServer(t, srv.URL)

	out := captureStdout(t, func() {
		if err := runDeployStatus(false, 0, outputTable); err != nil {
			t.Errorf("runDeployStatus: %v", err)
		}
	})
	if !strings.Contains(out, "URL:") || !strings.Contains(out, previewURLFixture) {
		t.Errorf("snapshot of finished build should carry url, got: %q", out)
	}
}

// TestRenderBuildStatus 直测渲染：失败任务出 Error 行、空可选字段不渲染、URL 行随值出现。
func TestRenderBuildStatus(t *testing.T) {
	t.Run("failed task renders error line", func(t *testing.T) {
		out := captureStdout(t, func() {
			renderBuildStatus(&api.BuildTask{
				ID: 7, AppKey: "myapp", Environment: "preview",
				CommitSha: "abc1234def", Status: "FAILED", Phase: "BUILD",
				ErrorCode: "BUILD_FAILED", ErrorMessage: "npm install failed",
			}, "")
		})
		if !strings.Contains(out, "[BUILD_FAILED] npm install failed") {
			t.Errorf("output missing error detail, got: %q", out)
		}
		if strings.Contains(out, "Image:") || strings.Contains(out, "Version:") || strings.Contains(out, "URL:") {
			t.Errorf("empty optional rows must not render, got: %q", out)
		}
	})

	t.Run("url renders as trailing row when present", func(t *testing.T) {
		out := captureStdout(t, func() {
			renderBuildStatus(&api.BuildTask{ID: 7, AppKey: "myapp", Status: "SUCCESS"}, "https://myapp.example")
		})
		if !strings.Contains(out, "URL:") || !strings.Contains(out, "https://myapp.example") {
			t.Errorf("URL row missing, got: %q", out)
		}
	})

	t.Run("formatBuildError single-sided fields", func(t *testing.T) {
		if got := formatBuildError(&api.BuildTask{ErrorMessage: "boom"}); got != "boom" {
			t.Errorf("message only = %q, want boom", got)
		}
		if got := formatBuildError(&api.BuildTask{ErrorCode: "E1"}); got != "E1" {
			t.Errorf("code only = %q, want E1", got)
		}
		if got := formatBuildError(&api.BuildTask{}); got != "" {
			t.Errorf("no error fields = %q, want empty", got)
		}
	})
}

// devTree 取裸仓库 deployBranch 分支最新提交的文件树
func devTree(t *testing.T, bareDir string) *object.Tree {
	t.Helper()
	r, err := git.PlainOpen(bareDir)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := r.Reference(plumbing.NewBranchReferenceName(deployBranch), true)
	if err != nil {
		t.Fatalf("dev branch missing on remote: %v", err)
	}
	c, err := r.CommitObject(ref.Hash())
	if err != nil {
		t.Fatal(err)
	}
	tree, err := c.Tree()
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// newMetaWithRole 答 GetResource 为给定角色/配对的 app，供承载环境定位测试
func newMetaWithRole(t *testing.T, role, pair string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200, "msg": "ok",
			"data": map[string]any{"key": "myapp", "name": "myapp", "type": "Make.App",
				"meta": map[string]any{"appRole": role, "pairAppKey": pair}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newCapturingRepoServer 答仓库地址并把请求体里的 appKey 抓到 *got
func newCapturingRepoServer(t *testing.T, got *string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AppKey string `json:"appKey"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		*got = body.AppKey
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200, "msg": "ok",
			"data": map[string]any{"properties": map[string]any{"env": map[string]any{
				"repository": map[string]any{"cloneUrl": srv.URL + "/" + body.AppKey + ".git"},
			}}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestDeployTargetsHostingApp 锁定「环境 → 承载 app」定位：仓库建在承载该环境的 app 名下
func TestDeployTargetsHostingApp(t *testing.T) {
	tests := []struct {
		name, role, pair, wantRepoKey string
		wantErr                       bool
	}{
		{"prod app 的 beta 环境挂在 pairAppKey", "prod", "myapp_beta_", "myapp_beta_", false},
		{"beta app 的 beta 环境就是自己", "beta", "myapp", "myapp", false},
		{"prod app 无配对时报错且不触仓库", "prod", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_ = setupDeployEnv(t)
			stubMetaServer(t, newMetaWithRole(t, tt.role, tt.pair).URL)
			var repoKey string
			t.Setenv(EnvRepoServerURL, newCapturingRepoServer(t, &repoKey).URL)

			var err error
			_ = captureStdout(t, func() { err = runDeploy(false, 0) })
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if repoKey != tt.wantRepoKey {
				t.Errorf("repository appKey = %q, want %q", repoKey, tt.wantRepoKey)
			}
		})
	}
}

func TestDeployRuntimeConfiguration(t *testing.T) {
	type snapshot map[string]string
	stale := snapshot{"configurationStatus": "Applied", "configurationVersion": "old", "appliedConfigurationVersion": "old"}
	applied := snapshot{"configurationStatus": "Applied", "configurationVersion": "new", "appliedConfigurationVersion": "new"}
	applying := snapshot{"configurationStatus": "Applying", "configurationVersion": "new", "appliedConfigurationVersion": "old"}
	empty := snapshot{"configurationStatus": "Applied", "configurationVersion": "empty", "appliedConfigurationVersion": "empty"}
	for _, tc := range []struct {
		name                                             string
		statusOnly, noTenant, noDeploymentID, slowSubmit bool
		receipt                                          string
		frames                                           []snapshot
		exit                                             int
	}{
		{name: "apply and wait", frames: []snapshot{applying, {"configurationStatus": "Applied", "configurationVersion": "new", "appliedConfigurationVersion": "old"}, applied}},
		{name: "status only", statusOnly: true},
		{name: "no deployment ID", noDeploymentID: true, exit: 1},
		{name: "no tenant", noTenant: true, exit: 1},
		{name: "API rejected", receipt: `{"code":403,"msg":"denied"}`, exit: 1},
		{name: "wrong receipt", receipt: `{"code":200,"data":{"status":"Ready","deploymentID":"prod-id","buildTaskId":"654"}}`, exit: 1},
		{name: "configuration failed", frames: []snapshot{{"configurationStatus": "Failed"}}, exit: 2},
		{name: "replaced build", frames: []snapshot{{"buildTaskID": "655"}}, exit: 1},
		{name: "stuck applying", frames: []snapshot{applying}, exit: 124},
		{name: "slow submit", slowSubmit: true, exit: 124},
		{name: "replaced batch", frames: []snapshot{applying, {"configurationVersion": "other"}}, exit: 1},
		{name: "stale snapshot", frames: []snapshot{stale, applied}},
		{name: "empty batch after Pending", frames: []snapshot{empty}, exit: 1},
		{name: "empty batch after Ready", receipt: `{"code":200,"data":{"status":"Ready","deploymentID":"beta-id","buildTaskId":"654"}}`, frames: []snapshot{empty}, exit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDeployEnv(t)
			stubPollInterval(t)
			sha := headSha(t)
			reads, writes := 0, 0
			overview := func(w http.ResponseWriter, _ *http.Request) {
				reads++
				beta := snapshot{"status": "Ready", "commitSha": sha, "buildTaskID": "654", "deploymentID": "beta-id"}
				switch {
				case writes == 0:
					maps.Copy(beta, stale)
				case len(tc.frames) > 0:
					maps.Copy(beta, tc.frames[min(reads-2, len(tc.frames)-1)])
				default:
					t.Error("unexpected poll after submission")
				}
				data := map[string]any{"tenantID": "90", "appKey": "myapp_beta_", "preview": beta, "production": snapshot{"deploymentID": "prod-id"}}
				if tc.noDeploymentID {
					delete(beta, "deploymentID")
				}
				if tc.noTenant {
					delete(data, "tenantID")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": data})
			}
			apply := func(w http.ResponseWriter, r *http.Request) {
				writes++
				if reads != 1 || r.Method != "POST" || r.URL.RawQuery != "appRole=beta" ||
					r.Header.Get("X-Make-Target") != "MakeService.UpdateResource" ||
					r.Header.Get("X-Make-App-Key") != "myapp_beta_" || r.Header.Get("X-Make-Source") != "cli" {
					t.Errorf("invalid apply request after %d reads: %s %s", reads, r.Method, r.URL)
				}
				var body map[string]string
				want := map[string]string{"tenantID": "90", "appKey": "myapp_beta_", "deploymentID": "beta-id"}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !maps.Equal(body, want) {
					t.Errorf("unexpected apply body %v, err %v", body, err)
				}
				if tc.slowSubmit {
					select {
					case <-r.Context().Done():
					case <-time.After(time.Second):
						t.Error("submit exceeded timeout")
					}
					return
				}
				if tc.receipt != "" {
					_, _ = fmt.Fprint(w, tc.receipt)
					return
				}
				_, _ = fmt.Fprint(w, `{"code":200,"data":{"status":"Pending","deploymentID":"beta-id","buildTaskId":"654"}}`)
			}
			srv, _ := newDeployServer(t, overview, apply, taskSnap(sha, "SUCCESS", "DEPLOY"))
			stubMetaServer(t, srv.URL)
			var err error
			out := captureStdout(t, func() {
				if tc.statusOnly {
					err = runDeployStatus(true, time.Second, outputTable)
				} else {
					err = runDeploy(false, 250*time.Millisecond)
				}
			})
			wantWrites := 1
			if tc.statusOnly || tc.noTenant || tc.noDeploymentID {
				wantWrites = 0
			}
			if writes != wantWrites || ExitCode(err) != tc.exit || (tc.exit == 0 && (reads != len(tc.frames)+1 || !strings.Contains(out, "Deployed"))) {
				t.Fatalf("writes=%d reads=%d err=%v output=%q", writes, reads, err, out)
			}
			if tc.exit != 0 && (strings.Contains(out, "Deployed") || !strings.Contains(err.Error(), "配置")) {
				t.Fatalf("premature success or missing configuration error: %q %v", out, err)
			}
		})
	}
}

func TestDeployUnchangedCommitAppliesConfiguration(t *testing.T) {
	setupDeployEnv(t)
	sha := headSha(t)
	remote := newBareRemote(t)
	repo, err := openRepo()
	if err != nil {
		t.Fatal(err)
	}
	if err := pushHead(repo, sha, remote, "", false); err != nil {
		t.Fatal(err)
	}
	gitPushFunc = func(r *git.Repository, commit, _, _ string, force bool) error {
		return pushHead(r, commit, remote, "", force)
	}
	writes := 0
	srv, _ := newDeployServer(t, nil, func(w http.ResponseWriter, r *http.Request) {
		writes++
		readyConfiguration(w, r)
	}, taskSnap(sha, "SUCCESS", "DEPLOY"))
	stubMetaServer(t, srv.URL)
	out := captureStdout(t, func() { err = runDeploy(false, time.Second) })
	if err != nil || writes != 1 || !strings.Contains(out, "Deployed") {
		t.Fatalf("unchanged commit: writes=%d err=%v output=%q", writes, err, out)
	}
}
