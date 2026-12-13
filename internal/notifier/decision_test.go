/**
 * [INPUT]: 依赖 notifier 包内 notifierEnabled / versionInChannel / shouldCheck / pendingUpdate / newUpdate / renderNotice（白盒）；internal/config 的通道常量
 * [OUTPUT]: 覆盖三态启用裁决、通道归属矩阵、本地构建的基准标签与展示版本、判定链穷举（含 wire 字段）、提示渲染的单元测试
 * [POS]: internal/notifier 模块 decision.go 的配套测试
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package notifier

import (
	"bytes"
	"strings"
	"testing"

	"github.com/qfeius/makecli/internal/config"
)

func boolPtr(b bool) *bool { return &b }

func TestNotifierEnabled(t *testing.T) {
	cases := []struct {
		name string
		env  string
		cfg  *bool
		want bool
	}{
		{"default on", "", nil, true},
		{"config off", "", boolPtr(false), false},
		{"config on", "", boolPtr(true), true},
		{"env off overrides config on", "false", boolPtr(true), false},
		{"env on overrides config off", "true", boolPtr(false), true},
		{"env invalid sinks to config", "garbage", boolPtr(false), false},
		{"env invalid sinks to default", "garbage", nil, true},
		{"env 0", "0", nil, false},
		{"env 1", "1", nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := notifierEnabled(c.env, c.cfg); got != c.want {
				t.Errorf("notifierEnabled(%q,%v) = %v, want %v", c.env, c.cfg, got, c.want)
			}
		})
	}
}

func TestVersionInChannel(t *testing.T) {
	cases := []struct {
		version string
		channel string
		want    bool
	}{
		{"1.0.0", config.ChannelStable, true},            // 正式版 ∈ stable
		{"v2.3.4", config.ChannelStable, true},           // v 前缀等价
		{"1.0.0", config.ChannelBeta, true},              // 正式版 ∈ beta（超集）
		{"v0.6.0-beta.1", config.ChannelBeta, true},      // 真 beta ∈ beta
		{"v0.6.0-beta.1", config.ChannelStable, false},   // 真 beta ∉ stable（现状语义）
		{"0.3.0-16-ga4765c1", config.ChannelBeta, false}, // 原始构建号须先提取基准标签
		{"v0.6.0-rc.1", config.ChannelBeta, false},       // 非 beta.N 预发布段不进 beta 通道
		{"DEV", config.ChannelStable, false},
		{"DEV", config.ChannelBeta, false},
		{"", config.ChannelStable, false},
		{"garbage", config.ChannelBeta, false},
	}
	for _, c := range cases {
		if got := versionInChannel(c.version, c.channel); got != c.want {
			t.Errorf("versionInChannel(%q, %q) = %v, want %v", c.version, c.channel, got, c.want)
		}
	}
}

func TestShouldCheck(t *testing.T) {
	for _, tc := range []struct {
		version, cmd, ci string
		want             bool
	}{
		{"1.0.0", "app", "", true},
		{"DEV", "app", "", false},
		{"1.0.0", "app", "true", false},
		{"1.0.0", "version", "", false},
		{"1.0.0", "update", "", false},
		{"1.0.0", "", "", false},
		{"v0.5.23-2-g1f8d604", "app", "", true},
		{"v1.0.0-2-g1f8d604-dirty", "app", "", true},
		{"v1.0.0-dirty", "app", "", true},
		{"v1.0.0-rc.1-2-g1f8d604", "app", "", false},
		{"v1.0.0-20261212000000-abcdef123456", "app", "", false},
		{"v0.6.0-beta.1-3-g123abcd", "app", "", false},
	} {
		if got := shouldCheck(tc.version, tc.cmd, tc.ci, config.ChannelStable); got != tc.want {
			t.Errorf("shouldCheck(%q,%q,ci=%q) = %v, want %v", tc.version, tc.cmd, tc.ci, got, tc.want)
		}
	}
	if !shouldCheck("v0.6.0-beta.1-3-g123abcd", "app", "", config.ChannelBeta) {
		t.Fatal("expected local beta build on beta channel")
	}
}

func TestPendingUpdate(t *testing.T) {
	for _, tc := range []struct {
		current, latest string
		want            bool
	}{
		{"1.0.0", "v2.0.0", true},
		{"1.0.0", "", false},
		{"1.0.0", "v1.0.0", false},
		{"0.3.0-16-ga4765c1", "v0.3.0", false},
		{"v1.0.0-2-g1f8d604-dirty", "v1.0.0", false},
		{"v0.5.23-2-g1f8d604", "v0.5.24", true},
		{"0.6.0-beta.1", "v0.6.0-beta.2", true},
		{"v0.6.0-beta.1-3-g123abcd", "v0.6.0-beta.2", true},
	} {
		got := pendingUpdate(tc.current, cacheData{LatestVersion: tc.latest})
		if (got != nil) != tc.want {
			t.Errorf("pendingUpdate(%q, %q) = %v, want pending=%v", tc.current, tc.latest, got, tc.want)
		}
	}
}

// 判定通过时 Update 携带完整 wire 字段：版本去 v 前缀，command/message 可被 agent 直接消费
func TestPendingUpdateFields(t *testing.T) {
	cache := cacheData{LatestVersion: "v2.0.0", HTMLURL: "https://example.com/r", Channel: config.ChannelStable}
	got := pendingUpdate("v1.0.0", cache)
	want := Update{
		Current: "1.0.0",
		Latest:  "2.0.0",
		URL:     "https://example.com/r",
		Command: "makecli update",
		Message: "makecli 2.0.0 available, current 1.0.0, run: makecli update",
	}
	if got == nil || *got != want {
		t.Fatalf("pendingUpdate = %+v, want %+v", got, want)
	}
}

// 提示框只含版本行与升级命令，不渲染 URL（URL 仅随 JSON _notice.update 给 agent）
func TestRenderNotice(t *testing.T) {
	var buf bytes.Buffer
	renderNotice(&buf, newUpdate("1.0.0", "v2.0.0", "https://example.com/r"))
	out := buf.String()
	for _, want := range []string{"1.0.0 → 2.0.0", "makecli update"} {
		if !strings.Contains(out, want) {
			t.Errorf("notice missing %q; got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "http") {
		t.Errorf("URL must not be rendered in the stderr notice; got:\n%s", out)
	}
}
