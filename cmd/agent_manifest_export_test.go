// [INPUT]: 助手只读回执、导出命令、声明式比对与部署预演。
// [OUTPUT]: 验证可直接复用的清单、精确数值、脱敏与预演零写入。
// [POS]: 导出与 Make.Agent 声明式入口的往返测试。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
package cmd

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

const exportFixture = `{
  "key":"assistant","name":"客服助手","appKey":"shop_beta","status":"disabled",
  "runtimeKey":"run","description":"客服","prompt":"欢迎\n请回答问题",
  "configVersion":{"id":"internal-revision"},
  "plugins":[
    {"id":"internal-model","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}},
    {"id":"internal-web","pluginKey":"channel_webchat","enabled":true,
     "versionPolicy":"pinned","pluginVersion":2,"resolvedPluginVersion":3,
     "bindingStatus":{"state":"active"},
     "config":{"token":"CANARY","rows":[{"value":"CANARY","label":"ok"}],
       "numbers":[18446744073709551617,0.1234567890123456789,1e400,"1e400"]},
     "secretFields":{"/config/rows/0/value":{"configured":true,"maskedValue":"CANARY"}}}
  ]
}`

func TestAgentManifestExportRoundTrip(t *testing.T) {
	for _, format := range []string{"yaml", "json"} {
		t.Run(format, func(t *testing.T) {
			out, err := runWave(t, func(w waveRequest) any {
				if w.path != "agent/v1/agent" || w.action != "GetResource" || w.body["appKey"] != "shop_beta" {
					t.Fatal("unexpected export request")
				}
				return json.RawMessage(exportFixture)
			}, "export", "assistant", "--app", "shop_beta", "--manifest", "--output", format)
			if err != nil {
				t.Fatal(err)
			}
			for _, banned := range []string{"CANARY", "internal-", "bindingStatus", "secretFields", "resolvedPluginVersion", "configVersion"} {
				if strings.Contains(out, banned) {
					t.Fatalf("leaked %s", banned)
				}
			}
			file := filepath.Join(t.TempDir(), "assistant."+format)
			writeTestFile(t, file, []byte(out))
			loaded, err := loadManifestsFromFile(file)
			if err != nil || len(loaded) != 1 {
				t.Fatalf("cannot read export: %v", err)
			}
			m := loaded[0]
			if m.Type != agentType || m.Key != "assistant" || m.Name != "客服助手" || m.AppKey != "shop_beta" {
				t.Fatal("wrong identity")
			}
			a, err := parseAgentManifest(m)
			if err != nil || len(a.plugins) != 2 {
				t.Fatalf("invalid Make.Agent: %v", err)
			}
			web := a.plugins[1]
			if web.PluginVersion == nil || *web.PluginVersion != 2 || web.VersionPolicy != "pinned" {
				t.Fatal("lost version pin")
			}
			cfg, err := json.Marshal(web.Config)
			if err != nil || string(cfg) != `{"numbers":[18446744073709551617,0.1234567890123456789,1e400,"1e400"],"rows":[{"label":"ok"}]}` {
				t.Fatal("config drift")
			}
			h := newManifestHarness(t)
			h.reply = func(w waveRequest) any {
				if w.path == "agent/v1/agent" && w.action == "GetResource" {
					switch w.body["key"] {
					case "assistant":
						return json.RawMessage(exportFixture)
					case "copy_agent":
						return waveResponse(404, nil, false)
					}
				}
				if w.path == "agent/v1/agent" && w.action == "ListResources" {
					return []any{}
				}
				t.Fatalf("unexpected request %s %s", w.path, w.action)
				return nil
			}
			h.compare(file, DiffSummary{Unchanged: 1})
			h.apply(file, "--dry-run")

			// 只改新助手标识与网页渠道开关，无需手工补清单外框。
			updated := strings.Replace(out, "assistant", "copy_agent", 1)
			last := strings.LastIndex(updated, "true")
			if last < 0 {
				t.Fatal("missing webchat switch")
			}
			updated = updated[:last] + "false" + updated[last+4:]
			writeTestFile(t, file, []byte(updated))
			h.compare(file, DiffSummary{Added: 1})
			if preview := h.apply(file, "--dry-run"); !strings.Contains(preview, "local plan only") {
				t.Fatal("missing local create plan")
			}
		})
	}
}

func TestAgentManifestExportRejectsUnsafeValuesBeforeOutput(t *testing.T) {
	for _, fixture := range []string{
		strings.Replace(exportFixture, `"label":"ok"`, `"label":"Bearer CANARY1234567890"`, 1),
		strings.Replace(exportFixture, `"description":"客服"`, `"description":"token=CANARY1234567890"`, 1),
	} {
		out, err := runWave(t, func(w waveRequest) any { return json.RawMessage(fixture) }, "export", "assistant", "--app", "shop_beta", "--manifest")
		if err == nil || strings.Contains(err.Error(), "CANARY") || strings.Contains(out, "CANARY") || strings.Contains(out, "Make.Agent") {
			t.Fatal("unsafe configuration was not rejected before writing the manifest")
		}
	}
}
