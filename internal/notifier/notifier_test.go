/**
 * [INPUT]: 依赖 testing/synctest、notifier 包内 Start / Finish / Pending / result / isStderrTTY（白盒）；internal/build、internal/update 的测试钩子
 * [OUTPUT]: 覆盖后台刷新落盘、新鲜缓存跳过、pending 发布（缓存即时 / 刷新后 / 抑制态）、JSON 与 Finish 共用等待窗口与仅 TTY 渲染的单元测试
 * [POS]: internal/notifier 模块 notifier.go 的配套测试，用 httptest 隔离网络
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package notifier

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/qfeius/makecli/internal/build"
	"github.com/qfeius/makecli/internal/config"
	"github.com/qfeius/makecli/internal/update"
)

func setBuildVersion(t *testing.T, v string) {
	t.Helper()
	t.Setenv("CI", "")
	t.Setenv(envEnable, "true")
	old := build.Version
	build.Version = v
	t.Cleanup(func() { build.Version = old })
}

func setTTY(t *testing.T, v bool) {
	t.Helper()
	old := isStderrTTY
	isStderrTTY = func() bool { return v }
	t.Cleanup(func() { isStderrTTY = old })
}

// mockLatest 启动 httptest 返回指定 latest release 并替换 update 的 API URL
func mockLatest(t *testing.T, tag string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"` + tag + `","html_url":"https://example.com/` + tag + `"}`))
	}))
	old := update.SetAPIBaseURLForTest(srv.URL)
	t.Cleanup(func() {
		update.SetAPIBaseURLForTest(old)
		srv.Close()
	})
}

func TestStartRefreshesCache(t *testing.T) {
	t.Setenv("MAKE_CLI_CONFIG_DIR", t.TempDir())
	setBuildVersion(t, "1.0.0")
	mockLatest(t, "v2.0.0")

	n := Start("app")
	<-n.done // 等后台刷新完成（测试内确定性）

	c, err := readCache()
	if err != nil {
		t.Fatalf("readCache: %v", err)
	}
	if c.LatestVersion != "v2.0.0" {
		t.Errorf("cache latest = %q, want v2.0.0", c.LatestVersion)
	}
}

func TestStartSkipsWhenFresh(t *testing.T) {
	t.Setenv("MAKE_CLI_CONFIG_DIR", t.TempDir())
	setBuildVersion(t, "1.0.0")

	if err := writeCache(cacheData{CheckedAt: time.Now(), LatestVersion: "v1.5.0", Channel: config.ChannelStable}); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	mockLatest(t, "v9.9.9") // 若被请求会污染缓存

	n := Start("app")
	<-n.done

	c, _ := readCache()
	if c.LatestVersion != "v1.5.0" {
		t.Errorf("fresh cache should be untouched, got %q", c.LatestVersion)
	}
}

func TestStartRefreshesBetaChannel(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.EnvConfigDir, dir)
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte("[settings]\nchannel = beta\n"), 0600); err != nil {
		t.Fatal(err)
	}
	setBuildVersion(t, "0.5.5")

	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`[{"tag_name":"v9.9.9-beta.1","prerelease":true,"html_url":"https://example.com/r"}]`))
	}))
	defer srv.Close()
	old := update.SetAPIBaseURLForTest(srv.URL)
	defer update.SetAPIBaseURLForTest(old)

	n := Start("app")
	<-n.done

	if gotPath != "/repos/qfeius/makecli/releases" {
		t.Fatalf("path = %s, want /repos/qfeius/makecli/releases (beta 走列表端点)", gotPath)
	}
	cache, err := readCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache.Channel != config.ChannelBeta {
		t.Fatalf("cache.Channel = %q, want beta", cache.Channel)
	}
	if cache.LatestVersion != "v9.9.9-beta.1" {
		t.Fatalf("cache.LatestVersion = %q, want v9.9.9-beta.1", cache.LatestVersion)
	}
}

func TestStartRefreshesOnChannelSwitch(t *testing.T) {
	// 新鲜但跨通道的缓存必须触发刷新
	dir := t.TempDir()
	t.Setenv(config.EnvConfigDir, dir)
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte("[settings]\nchannel = beta\n"), 0600); err != nil {
		t.Fatal(err)
	}
	setBuildVersion(t, "0.5.5")
	if err := writeCache(cacheData{CheckedAt: time.Now(), LatestVersion: "v0.5.5", Channel: config.ChannelStable}); err != nil {
		t.Fatal(err)
	}

	requested := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = true
		_, _ = w.Write([]byte(`[{"tag_name":"v0.6.0-beta.1","prerelease":true}]`))
	}))
	defer srv.Close()
	old := update.SetAPIBaseURLForTest(srv.URL)
	defer update.SetAPIBaseURLForTest(old)

	n := Start("app")
	<-n.done

	if !requested {
		t.Fatal("fresh-but-cross-channel cache must trigger refresh")
	}
}

func TestFinishDisabledDoesNotBlock(t *testing.T) {
	t.Setenv("MAKE_CLI_CONFIG_DIR", t.TempDir())
	setBuildVersion(t, "1.0.0")
	t.Setenv("MAKE_CLI_UPDATE_NOTIFIER", "false")
	setTTY(t, true)
	_ = writeCache(cacheData{CheckedAt: time.Now(), LatestVersion: "v2.0.0"})

	n := Start("app")
	done := make(chan struct{})
	go func() { n.Finish(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Finish blocked too long")
	}
}

// captureStderr 用管道劫持 os.Stderr 运行 fn，返回其间写入的内容
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w
	outC := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		outC <- buf.String()
	}()
	fn()
	_ = w.Close()
	os.Stderr = orig
	return <-outC
}

// 新鲜且更新的缓存：Start 零网络即写入 pending，不起 goroutine
func TestStartPublishesPendingFromCache(t *testing.T) {
	t.Setenv("MAKE_CLI_CONFIG_DIR", t.TempDir())
	setBuildVersion(t, "1.0.0")
	if err := writeCache(cacheData{CheckedAt: time.Now(), LatestVersion: "v2.0.0", HTMLURL: "https://example.com/r", Channel: config.ChannelStable}); err != nil {
		t.Fatal(err)
	}
	mockLatest(t, "v9.9.9") // 若被请求会污染 pending

	n := Start("app")
	<-n.done

	u := Pending()
	if u == nil || u.Latest != "2.0.0" || u.URL != "https://example.com/r" {
		t.Fatalf("Pending() = %+v, want latest 2.0.0 from cache", u)
	}
}

// 过期缓存：后台刷新落盘后重写 pending
func TestStartPublishesPendingAfterRefresh(t *testing.T) {
	t.Setenv("MAKE_CLI_CONFIG_DIR", t.TempDir())
	setBuildVersion(t, "1.0.0")
	mockLatest(t, "v2.0.0")

	n := Start("app")
	<-n.done

	if u := Pending(); u == nil || u.Latest != "2.0.0" {
		t.Fatalf("Pending() = %+v, want latest 2.0.0 after refresh", u)
	}
}

// 开关关闭或命中 skipCommands：即使缓存有更新，pending 也保持 nil
func TestStartLeavesPendingNilWhenSuppressed(t *testing.T) {
	seed := func(t *testing.T) {
		t.Helper()
		t.Setenv("MAKE_CLI_CONFIG_DIR", t.TempDir())
		setBuildVersion(t, "1.0.0")
		if err := writeCache(cacheData{CheckedAt: time.Now(), LatestVersion: "v2.0.0", Channel: config.ChannelStable}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("disabled", func(t *testing.T) {
		seed(t)
		t.Setenv("MAKE_CLI_UPDATE_NOTIFIER", "false")
		n := Start("app")
		<-n.done
		if Pending() != nil {
			t.Fatal("disabled notifier must leave pending nil")
		}
	})
	t.Run("ci", func(t *testing.T) {
		seed(t)
		t.Setenv("CI", "true")
		n := Start("app")
		<-n.done
		if Pending() != nil {
			t.Fatal("CI must leave pending nil")
		}
	})
	t.Run("skip command", func(t *testing.T) {
		seed(t)
		n := Start("update")
		<-n.done
		if Pending() != nil {
			t.Fatal("skipCommands must leave pending nil")
		}
	})
}

// TTY 是 stderr 渲染唯一的门槛：同一份 pending，非 TTY 静默、TTY 打印
func TestFinishRendersOnlyOnTTY(t *testing.T) {
	for _, tty := range []bool{false, true} {
		setTTY(t, tty)
		n := &Notifier{done: make(chan struct{})}
		n.pending.Store(newUpdate("1.0.0", "v2.0.0", ""))
		close(n.done)
		out := captureStderr(t, n.Finish)
		if got := strings.Contains(out, "1.0.0 → 2.0.0"); got != tty {
			t.Errorf("tty=%v: rendered=%v; stderr:\n%s", tty, got, out)
		}
	}
}

func TestResultAndFinishShareDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := &Notifier{done: make(chan struct{})}
		start := time.Now()
		if u := n.result(); u != nil {
			t.Fatalf("unexpected notice: %+v", u)
		}
		n.Finish()
		if elapsed := time.Since(start); elapsed != finishDeadline {
			t.Fatalf("total wait = %v, want %v", elapsed, finishDeadline)
		}
	})
}
