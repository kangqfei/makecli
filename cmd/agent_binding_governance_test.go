// [INPUT]: 命令参数与服务端脱敏回执。
// [OUTPUT]: 连接器引用体检的正反例。
// [POS]: 命令行边界，区分标准输出和诊断流。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
package cmd

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/qfeius/makecli/internal/api"
)

func TestBindingStatusTriFieldDecodeAndRender(t *testing.T) {
	// 1. 新服务端三段状态字段解码（#7348 / #7350）
	rawNew := `{
		"id": "pb_gl_1",
		"pluginKey": "connector_gitlab",
		"enabled": true,
		"versionPolicy": "latest",
		"resolvedPluginVersion": 4,
		"config": {"authMode": "app_shared", "baseUrl": "https://git.qtech.cn", "connectionId": "vc2_bad"},
		"bindingStatus": {
			"state": "failed",
			"referenceStatus": "invalid",
			"connectivity": "untested",
			"checkedAt": "2026-12-24T04:00:00Z",
			"missing": ["credential_host_mismatch"]
		}
	}`
	var plugin api.AgentPlugin
	if err := json.Unmarshal([]byte(rawNew), &plugin); err != nil {
		t.Fatalf("unmarshal new bindingStatus failed: %v", err)
	}
	if plugin.BindingStatus == nil ||
		plugin.BindingStatus.State != "failed" ||
		plugin.BindingStatus.ReferenceStatus != "invalid" ||
		plugin.BindingStatus.Connectivity != "untested" ||
		plugin.BindingStatus.CheckedAt != "2026-12-24T04:00:00Z" ||
		len(plugin.BindingStatus.Missing) != 1 ||
		plugin.BindingStatus.Missing[0] != "credential_host_mismatch" {
		t.Fatalf("unexpected decoded bindingStatus: %+v", plugin.BindingStatus)
	}

	// 捕获 stdout 验证表格渲染完整呈现三段状态与 missing 原因
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	renderErr := renderBindingInfo(&plugin)
	_ = w.Close()
	os.Stdout = origStdout
	outBytes, _ := io.ReadAll(r)
	_ = r.Close()
	if renderErr != nil {
		t.Fatalf("renderBindingInfo failed: %v", renderErr)
	}
	out := string(outBytes)
	for _, want := range []string{"failed", "Reference Status", "invalid", "Connectivity", "untested", "Checked At", "credential_host_mismatch"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected rendered binding info to contain %q, got:\n%s", want, out)
		}
	}

	// 2. 兼容旧服务端响应（不含 referenceStatus/connectivity/checkedAt）
	rawOld := `{"id":"pb_1","pluginKey":"channel_feishu","enabled":true,"bindingStatus":{"state":"pending","missing":["callback_service"]}}`
	var legacy api.AgentPlugin
	if err := json.Unmarshal([]byte(rawOld), &legacy); err != nil {
		t.Fatalf("unmarshal legacy bindingStatus failed: %v", err)
	}
	if legacy.BindingStatus == nil || legacy.BindingStatus.State != "pending" || legacy.BindingStatus.ReferenceStatus != "" {
		t.Fatalf("unexpected legacy bindingStatus: %+v", legacy.BindingStatus)
	}
}

func TestDoctorLiveSharedReference(t *testing.T) {
	const id = "vc2_0123456789abcdef0123456789abcdef"
	for _, status := range []string{"invalid", "valid", "unverified"} {
		out, err := runWave(t, func(w waveRequest) any {
			switch w.path {
			case "agent/v1/runtime":
				return json.RawMessage(`[{"key":"run","meta":{"online":true}}]`)
			case "agent/v1/plugin":
				return json.RawMessage(`{"key":"connector_gitlab","type":"toolset","status":"available","version":1}`)
			default:
				return json.RawMessage(`{"appKey":"shop","key":"demo","runtimeKey":"run","plugins":[{"id":"b","pluginKey":"connector_gitlab","enabled":true,"config":{"connectionId":"` + id + `","secret":"canary"},"bindingStatus":{"state":"active","referenceStatus":"` + status + `"}}]}`)
			}
		}, "doctor", "demo", "--app", "shop", "--output", "json")
		if !json.Valid([]byte(out)) || strings.Contains(out, "canary") || !strings.Contains(out, id) || !strings.Contains(out, "connector_gitlab") || (err == nil) != (status == "valid") || strings.Contains(out, "FAIL") != (status != "valid") {
			t.Fatalf("%s: %s %v", status, out, err)
		}
	}
	if got := credentialChecks([]api.AgentPlugin{{Config: map[string]any{"connectionId": "canary"}}}); strings.Contains(got[0].Detail, "canary") {
		t.Fatal("unsafe id")
	}
}
