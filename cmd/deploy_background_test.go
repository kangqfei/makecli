/**
 * [INPUT]: 临时 Git 工程、模拟部署服务与当前测试二进制。
 * [OUTPUT]: 验证普通部署异步交接、进程隔离和后台配置提交。
 * [POS]: deploy_background.go 的进程级回归测试。
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestDeployBackgroundStartFailure(t *testing.T) {
	setupDeployEnv(t)
	scheduleDeployConfiguration = func(string, string) (string, error) { return "", errors.New("start failed") }
	err := runDeploy(false, 0)
	if err == nil || !strings.Contains(err.Error(), "start failed") {
		t.Fatalf("expected scheduling error, got %v", err)
	}
}

func TestDeployConfigurationChild(t *testing.T) {
	if os.Getenv("MAKECLI_TEST_CONFIG_CHILD") != "1" {
		return
	}
	app := newAppCmd()
	app.SetArgs([]string{"__deploy-config"})
	if err := app.Execute(); err != nil {
		t.Fatal(err)
	}
}

func TestDeployBackgroundProcess(t *testing.T) {
	setupDeployEnv(t)
	sha := headSha(t)
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	received := make(chan struct{}, 1)
	srv, _ := newDeployServer(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-flag-credential" {
			t.Error("wrong token source")
		}
		received <- struct{}{}
		select {
		case <-release:
		case <-time.After(4 * time.Second):
			t.Error("parent blocked on apply")
		}
		_, _ = fmt.Fprint(w, `{"code":200,"data":{"status":"Pending","deploymentID":"beta-id","buildTaskId":"654"}}`)
	}, taskSnap(sha, "SUCCESS", "DEPLOY"))
	stubMetaServer(t, srv.URL)
	oldToken := AccessToken
	AccessToken = "test-flag-credential"
	t.Cleanup(func() { AccessToken = oldToken })
	child := exec.Command(os.Args[0], "-test.run=^TestDeployConfigurationChild$")
	child.Env = append(os.Environ(), "MAKECLI_TEST_CONFIG_CHILD=1")
	path, err := startDeployWorker(child, "myapp", sha)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(path) }()
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not apply configuration")
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		log, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(log), AccessToken) || strings.Contains(strings.Join(child.Args, " "), AccessToken) {
			t.Fatal("token exposed")
		}
		if strings.Contains(string(log), "Beta runtime configuration submitted") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing submission receipt: %s", log)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
