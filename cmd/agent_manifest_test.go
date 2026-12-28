// 进程内驱动真实 Cobra 和 API 客户端。按路径和 X-Make-Target 从公开契约选择请求 Schema，含 Entity 和 Agent 的精确数值比较。
package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qfeius/makecli/internal/api"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/spf13/cobra"
)

type manifestHarness struct {
	t     *testing.T
	calls []waveRequest
	reply func(waveRequest) any
	meta  func(string) map[string]any
}

func newManifestHarness(t *testing.T) *manifestHarness {
	t.Helper()
	agentCreateTestRoot(t, "https://example.invalid")
	h := &manifestHarness{t: t, meta: func(app string) map[string]any {
		if strings.HasSuffix(app, "_beta") {
			return map[string]any{"key": app, "meta": map[string]any{"appRole": "beta", "pairAppKey": strings.TrimSuffix(app, "_beta"), "appID": "instance-" + app}}
		}
		return map[string]any{"key": app, "meta": map[string]any{"appRole": "prod", "pairAppKey": app + "_beta", "appID": "instance-" + app}}
	}}
	raw, err := os.ReadFile("../internal/api/testdata/public.wave1a.openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("mem:///wave1a.json", doc); err != nil {
		t.Fatal(err)
	}
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	http.DefaultTransport = waveTransport(func(r *http.Request) (*http.Response, error) {
		w := waveRequest{path: strings.TrimPrefix(r.URL.Path, "/api/make/"), action: strings.TrimPrefix(r.Header.Get("X-Make-Target"), "MakeService.")}
		if w.path == "user/v1/info" && r.Method == "GET" {
			h.calls = append(h.calls, w)
			return waveResponse(200, h.reply(w), false), nil
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost {
			t.Fatalf("bad request %s", w.path)
		}
		schemaVal, schemaErr := jsonschema.UnmarshalJSON(bytes.NewReader(data))
		if schemaErr != nil {
			t.Fatalf("bad JSON request %s: %v", w.path, schemaErr)
		}
		if err := json.Unmarshal(data, &w.body); err != nil {
			// 允许合法 RFC 8259 超 float64 数值（如 1e400）通过 UseNumber 进入 mock body。
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.UseNumber()
			if err := dec.Decode(&w.body); err != nil {
				t.Fatalf("bad request %s: %v", w.path, err)
			}
		}
		w.raw = string(data)
		h.calls = append(h.calls, w)
		switch {
		case strings.HasPrefix(w.path, "agent/v1/"):
			path := strings.TrimPrefix(w.path, "agent/v1")
			wantCap := ""
			if path == "/plugin" || path == "/plugin/file" {
				wantCap = api.PluginPackageV1
			}
			headerApp := r.Header.Get("X-Make-App-Key")
			bodyApp, hasBodyApp := w.body["appKey"]
			if r.URL.RawQuery != "" || r.Header.Values("X-Dry-Run") != nil || r.Header.Get("X-Make-Agent-Capabilities") != wantCap ||
				!strings.HasSuffix(headerApp, "_beta") ||
				(hasBodyApp && headerApp != fmt.Sprint(bodyApp)) ||
				(!hasBodyApp && (path != "/agent" || w.action != "ListResources")) {
				t.Fatalf("unsafe Agent route: %s %s (cap=%q want=%q)", w.path, w.action, r.Header.Get("X-Make-Agent-Capabilities"), wantCap)
			}
			allowedHeaders := []string{"Content-Type", "Authorization", "X-Make-Target", "X-Make-Source", "X-Make-App-Key", "X-Tenant-Id", "Traceparent", "X-Log-Id"}
			if wantCap != "" {
				allowedHeaders = append(allowedHeaders, "X-Make-Agent-Capabilities")
			}
			for k := range r.Header {
				if !slices.Contains(allowedHeaders, k) {
					t.Fatalf("unexpected header %s on %s", k, path)
				}
			}
			target := doc
			for _, k := range []string{"paths", path, "post", "x-make-targets", r.Header.Get("X-Make-Target")} {
				m, _ := target.(map[string]any)
				target = m[k]
			}
			spec, _ := target.(map[string]any)
			if spec["x-make-audience"] != "public" {
				t.Fatalf("non-public path or action %s %s", w.path, w.action)
			}
			ref := spec["request"].(map[string]any)["$ref"].(string)
			schema, err := compiler.Compile("mem:///wave1a.json" + ref)
			if err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(schemaVal); err != nil {
				t.Fatalf("%s %s: %v", path, w.action, err)
			}
		case w.path == "meta/v1/app" && w.action == "GetResource":
			return waveResponse(200, h.meta(w.body["key"].(string)), false), nil
		case strings.HasPrefix(w.path, "meta/v1/"):
			if w.action == "ListResources" && r.URL.Query().Get("appRole") != "beta" {
				t.Fatal("legacy baseline changed")
			}
		default:
			t.Fatalf("unexpected route %s", w.path)
		}
		if h.reply == nil {
			t.Fatalf("unexpected request: %s %s", w.path, w.action)
		}
		reply := h.reply(w)
		if resp, ok := reply.(*http.Response); ok {
			return resp, nil
		}
		return waveResponse(200, reply, true), nil
	})
	return h
}

func (h *manifestHarness) run(verb, path string, args ...string) (string, error) {
	h.t.Helper()
	h.calls = nil
	cmd := newApplyCmd()
	if verb == "diff" {
		cmd = newDiffCmd()
		args = append([]string{"--output", "json"}, args...)
	}
	cmd.SilenceErrors = true
	cmd.SetArgs(append([]string{"-f", path}, args...))
	var err error
	out := captureStdout(h.t, func() { err = cmd.Execute() })
	return out, err
}

func (h *manifestHarness) compare(path string, want DiffSummary, args ...string) DiffResult {
	h.t.Helper()
	out, err := h.run("diff", path, args...)
	drift := want.Added+want.Changed+want.Removed > 0
	if drift && !errors.Is(err, errDiffFound) || !drift && err != nil {
		h.t.Fatalf("diff: %v, %s", err, out)
	}
	var got DiffResult
	if json.Unmarshal([]byte(out), &got) != nil || got.Summary != want {
		h.t.Fatalf("want %+v, got %s", want, out)
	}
	return got
}

func (h *manifestHarness) apply(path string, args ...string) string {
	h.t.Helper()
	out, err := h.run("apply", path, args...)
	if err != nil {
		h.t.Fatalf("apply: %v, %s", err, out)
	}
	return out
}

const legacyManifests = `type: Make.App
key: shop
name: 商店
---
type: Make.Entity
key: orders
appKey: shop
properties: {fields: []}
---
type: Make.Relation
key: owns
appKey: shop
properties:
  from: {entityKey: orders, cardinality: one}
  to: {entityKey: orders, cardinality: many}
`

func TestManifestLegacyAndMixed(t *testing.T) {
	h := newManifestHarness(t)
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	writeTestFile(t, path, []byte(legacyManifests))
	var writes []string
	h.reply = func(w waveRequest) any {
		switch w.action {
		case "ListResources":
			return []any{}
		case "GetResource":
			return waveResponse(404, nil, false)
		default:
			writes = append(writes, w.path)
			if w.path == "agent/v1/agent" {
				return w.body
			}
			return map[string]any{}
		}
	}
	const want = `{
  "appKey": "shop",
  "entities": [
    {
      "key": "orders",
      "status": "added"
    }
  ],
  "relations": [
    {
      "key": "owns",
      "status": "added"
    }
  ],
  "summary": {
    "added": 2,
    "removed": 0,
    "changed": 0,
    "unchanged": 0
  }
}
`
	if got, err := h.run("diff", path); !errors.Is(err, errDiffFound) || got != want || len(h.calls) != 3 {
		t.Fatalf("legacy diff changed: %v %q", err, got)
	}
	if got := h.apply(path); got != "App 'shop' updated\nEntity 'orders' created\nRelation 'owns' created\nApplied 3 resources successfully\n" || len(h.calls) != 6 {
		t.Fatalf("legacy apply changed: %q", got)
	}
	for _, w := range h.calls {
		if !strings.HasPrefix(w.path, "meta/") {
			t.Fatal(w.path)
		}
	}
	if _, err := h.run("apply", path, "--dry-run"); err == nil || len(h.calls) != 0 {
		t.Fatal("legacy dry-run must be rejected before requests")
	}
	writeTestFile(t, path, []byte("type: Make.Agent\nkey: assistant\nproperties: {model: demo}\n---\n"+legacyManifests))
	if _, err := h.run("apply", path, "--dry-run"); err == nil || !strings.Contains(err.Error(), "Make.AgentSkill") || len(h.calls) != 0 {
		t.Fatalf("mixed dry-run: %v", err)
	}
	h.compare(path, DiffSummary{Added: 3})
	writes = nil
	h.apply(path)
	if !slices.Equal(writes, []string{"meta/v1/app", "meta/v1/entity", "meta/v1/relation", "agent/v1/agent"}) {
		t.Fatal(writes)
	}
}

func TestManifestAgentLifecycle(t *testing.T) {
	h := newManifestHarness(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "agents.yml")
	writeTestFile(t, filepath.Join(dir, "prompt.md"), []byte("hello\n"))
	writeTestFile(t, path, []byte(`type: Make.Agent
appKey: shop
key: assistant
name: 客服助手
properties:
  description: original
  runtimeKey: main
  promptFile: ./prompt.md
  model: small
  plugins:
    - pluginKey: tool
      versionPolicy: pinned
      pluginVersion: 1
      enabled: true
      config: {mode: strict}
    - pluginKey: absent_on_create
      state: absent
`))
	var current map[string]any
	var mutations []waveRequest
	dry := false
	ids := map[string]bool{}
	h.reply = func(w waveRequest) any {
		if w.action == "GetResource" && w.path == "agent/v1/agent" {
			if current == nil {
				return waveResponse(404, nil, false)
			}
			return current
		}
		if w.action == "ListResources" && w.path == "agent/v1/agent" {
			if current == nil {
				return []any{}
			}
			return []any{current}
		}
		if w.action == "GetResource" && w.path == "agent/v1/plugin" {
			return map[string]any{"key": "tool", "type": "tool", "version": 1}
		}
		if w.action == "CreateResource" {
			if dry || current != nil || w.body["status"] != "disabled" || w.body["prompt"] != "hello\n" || w.body["name"] != "客服助手" || len(w.body["plugins"].([]any)) != 2 {
				t.Fatalf("unexpected create %+v", w)
			}
			current = w.body
			plugins := current["plugins"].([]any)
			for i, raw := range plugins {
				p := raw.(map[string]any)
				p["id"] = fmt.Sprint("b", i)
				if p["pluginKey"] == "make_model" {
					p["config"].(map[string]any)["extra"] = 7
				}
			}
			current["plugins"] = append(plugins,
				map[string]any{"pluginKey": "channel_feishu", "id": "feishu", "enabled": true, "config": map[string]any{"untouched": "canary"}},
				map[string]any{"pluginKey": "old", "id": "b2", "enabled": true, "config": map[string]any{}})
			current["configVersion"] = map[string]any{"id": "r0"}
			return current
		}
		id, _ := w.body["requestId"].(string)
		want := fmt.Sprint("r", len(mutations))
		if dry {
			want = "r0"
		}
		if id == "" || ids[id] || (w.body["dryRun"] == true) != dry || w.body["expectedConfigVersionId"] != want || w.body["plugins"] != nil {
			t.Fatalf("unsafe mutation %+v", w)
		}
		ids[id] = true
		mutations = append(mutations, w)
		r := map[string]any{"key": "assistant", "appKey": "shop_beta", "configVersion": map[string]any{"id": fmt.Sprint("r", len(mutations))}}
		if dry {
			r["configVersion"] = map[string]any{"id": "projection"}
		}
		return r
	}
	h.compare(path, DiffSummary{Added: 1})
	dry = true
	if out := h.apply(path, "--dry-run"); !strings.Contains(out, "local plan only") || len(h.calls) != 4 {
		t.Fatal(out)
	}
	dry = false
	h.apply(path)
	h.compare(path, DiffSummary{Unchanged: 1})
	if len(h.calls) != 2 {
		t.Fatalf("unrelated resources fetched: %v", h.calls)
	}
	writeTestFile(t, path, []byte(`key: assistant
appKey: shop
type: Make.Agent
properties:
  description: ""
  model: large
  plugins:
    - pluginKey: tool
      enabled: false
    - pluginKey: another
      versionPolicy: latest
    - pluginKey: old
      state: absent
`))
	d := h.compare(path, DiffSummary{Changed: 1})
	if strings.Contains(d.Agents[0].Detail, "feishu") || strings.Contains(d.Agents[0].Detail, "canary") {
		t.Fatal(d)
	}
	for _, dry = range []bool{true, false} {
		mutations = nil
		var args []string
		if dry {
			args = []string{"--dry-run"}
		}
		out := h.apply(path, args...)
		if len(mutations) != 5 || strings.Contains(out, "canary") {
			t.Fatalf("%s %+v", out, mutations)
		}
		for i, w := range mutations {
			body := w.body
			switch i {
			case 0:
				if w.path != "agent/v1/agent" || w.action != "UpdateResource" || body["description"] != "" || body["name"] != nil || body["prompt"] != nil || body["runtimeKey"] != nil || body["status"] != nil {
					t.Fatal(w)
				}
			case 1:
				if body["bindingId"] != "b0" || !jsonDeepEqual(body["config"], map[string]any{"modelKey": "large", "extra": 7}) {
					t.Fatal(w)
				}
			case 2:
				if body["bindingId"] != "b1" || body["enabled"] != false || body["config"] != nil || body["pluginVersion"] != nil || body["pluginKey"] != nil {
					t.Fatal(w)
				}
			case 3:
				// 容量充足时保持清单声明顺序，先执行新增再执行删除，防止新增失败误删旧绑定。
				if body["pluginKey"] != "another" || body["bindingId"] != nil || body["config"] != nil || body["versionPolicy"] != "latest" {
					t.Fatal(w)
				}
			case 4:
				if w.path != "agent/v1/agent/plugin-binding" || w.action != "DeleteResource" || body["bindingId"] != "b2" || body["pluginKey"] != nil {
					t.Fatal(w)
				}
			}
		}
	}
}

func TestManifestRejectsUnsafeBatchBeforeRequests(t *testing.T) {
	h := newManifestHarness(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.yaml")
	outside := testSkillDir(t)
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, skillEntry), filepath.Join(dir, "entry.md")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ kind, props string }{
		{agentType, `plugins: [{pluginKey: demo, config: {nested: [{clientSecret: CANARY}]}}]`},
		{agentType, `plugins: [{pluginKey: demo, config: {headers: [{value: "Bearer CANARY"}]}}]`},
		{agentType, `plugins: [{pluginKey: demo, config: {key: "-----BEGIN PRIVATE KEY-----"}}]`},
		{agentType, `plugins: [{pluginKey: demo, config: {auth: "sk-CANARY12345678"}}]`},
		{agentType, `plugins: [{pluginKey: demo, config: {token: null}}]`},
		{agentType, `plugins: [{pluginKey: demo, skillKey: guide}]`},
		{agentType, `plugins: [{pluginKey: demo, state: absent, config: {password: CANARY}}]`},
		{agentType, `plugins: [{pluginKey: demo, versionPolicy: latest, pluginVersion: 1}]`},
		{agentType, `plugins: [{pluginKey: demo, state: deleted}]`},
		{agentType, `plugins: [{pluginKey: demo, config: null}]`},
		{agentType, `plugins: [{pluginKey: demo, enabled: "false"}]`},
		{agentType, `plugins: [{pluginKey: demo}, {pluginKey: demo, state: absent}]`},
		{agentType, `model: abc, plugins: [{pluginKey: make_model, config: {modelKey: abc}}]`},
		{agentType, `prompt: "", promptFile: entry.md`},
		{agentType, `promptFile: link/SKILL.md`},
		{agentType, `promptFile: entry.md`},
		{agentType, `promptFile: ../outside.md`},
		{agentType, `promptFile: /etc/hosts`},
		{agentType, `status: invalid`},
		{agentSkillType, `path: entry.md`},
		{agentSkillType, `path: link`},
		{agentSkillType, `path: link/SKILL.md`},
		{agentSkillType, `path: ../package`},
		{agentSkillType, `path: C:/outside`},
	} {
		writeTestFile(t, path, []byte(legacyManifests+"---\nkey: assistant\ntype: "+tc.kind+"\nproperties: {"+tc.props+"}\n"))
		for _, verb := range []string{"apply", "diff"} {
			out, err := h.run(verb, path)
			if err == nil || strings.Contains(err.Error()+out, "CANARY") || len(h.calls) != 0 {
				t.Fatalf("unsafe %s for %s: calls=%d err=%v", verb, tc.props, len(h.calls), err)
			}
		}
	}
}

func TestManifestAgentConflictsAndMissingBeta(t *testing.T) {
	for _, mode := range []string{"missing beta", "self pair", "unknown role", "wrong app", "ambiguous", "missing revision", "conflict", "binding conflict", "empty response", "unchanged", "no plugins managed"} {
		t.Run(mode, func(t *testing.T) {
			h := newManifestHarness(t)
			path := filepath.Join(t.TempDir(), "resources.yml")
			props := `description: new, plugins: [{pluginKey: old, state: absent}, {pluginKey: other, enabled: false}]`
			switch mode {
			case "unchanged":
				props = `plugins: [{pluginKey: gone, state: absent}, {pluginKey: other}]`
			case "no plugins managed":
				props = `plugins: []`
			}
			writeTestFile(t, path, []byte("type: Make.Agent\nkey: assistant\nappKey: shop\nproperties: {"+props+"}\n"))
			invalidTarget := false
			h.meta = func(app string) map[string]any {
				pair, role := "shop_beta", "prod"
				switch mode {
				case "missing beta":
					pair = ""
				case "self pair":
					pair = app
				case "unknown role":
					role = "unexpected"
				case "wrong app":
					app = "another"
				}
				invalidTarget = pair != "shop_beta" || role != "prod" || app != "shop"
				return map[string]any{"key": app, "meta": map[string]any{"appRole": role, "pairAppKey": pair}}
			}
			var writes int
			h.reply = func(w waveRequest) any {
				if invalidTarget {
					t.Fatal("attempted Agent request without verified Beta")
				}
				if w.action == "GetResource" {
					if mode == "empty response" {
						return map[string]any{}
					}
					plugins := []any{map[string]any{"pluginKey": "old", "id": "first"}, map[string]any{"pluginKey": "other", "id": "other", "enabled": true}}
					if mode == "ambiguous" {
						plugins = append(plugins, map[string]any{"pluginKey": "old", "id": "second"})
					}
					current := map[string]any{"appKey": "shop_beta", "key": "assistant", "plugins": plugins}
					if mode != "missing revision" {
						current["configVersion"] = map[string]any{"id": "r0"}
					}
					return current
				}
				writes++
				if mode == "binding conflict" && writes == 1 {
					return map[string]any{"key": "assistant", "appKey": "shop_beta", "configVersion": map[string]any{"id": "r1"}}
				}
				return waveResponse(409, map[string]string{"reason": "config_version_conflict", "currentRevision": "r9"}, true)
			}
			if mode == "unchanged" || mode == "no plugins managed" {
				h.compare(path, DiffSummary{Unchanged: 1})
				h.apply(path)
				if writes != 0 {
					t.Fatal("implicit binding update")
				}
				return
			}
			_, err := h.run("apply", path)
			if err == nil {
				t.Fatal("expected rejection")
			}
			switch mode {
			case "conflict", "binding conflict":
				want := 1
				if mode == "binding conflict" {
					want = 2
				}
				if writes != want || !strings.Contains(err.Error(), "config_version_conflict") || !strings.Contains(err.Error(), "currentRevision=r9") {
					t.Fatal(writes, err)
				}
			case "ambiguous":
				if !strings.Contains(err.Error(), "ambiguous") || writes != 0 {
					t.Fatal(writes, err)
				}
			default:
				if writes != 0 {
					t.Fatal("unexpected mutation", mode)
				}
			}
		})
	}
}

func TestManifestBindingConfigAndVersion(t *testing.T) {
	h := newManifestHarness(t)
	path := filepath.Join(t.TempDir(), "manifest.yml")
	writeTestFile(t, path, []byte(`type: Make.Agent
key: assistant
appKey: shop
properties:
  plugins:
    - pluginKey: tool
      enabled: true
      config: {mode: strict, retries: 3}
      versionPolicy: pinned
      pluginVersion: 3
    - pluginKey: other
      versionPolicy: latest
`))
	writes := 0
	h.reply = func(w waveRequest) any {
		if w.action == "GetResource" {
			return json.RawMessage(`{"appKey":"shop_beta","key":"assistant","configVersion":{"id":"r0"},"plugins":[{"id":"b1","pluginKey":"tool","enabled":true,"versionPolicy":"latest","config":{"mode":"other","retries":3},"secretFields":{"/key":{"configured":true,"maskedValue":"CANARY"}}},{"id":"b2","pluginKey":"other","versionPolicy":"pinned","pluginVersion":2,"config":{"id":2}}]}`)
		}
		writes++
		if w.action != "UpdateResource" || w.path != "agent/v1/agent/plugin-binding" || w.body["enabled"] != nil {
			t.Fatal(w)
		}
		if writes == 1 && (w.body["bindingId"] != "b1" || w.body["versionPolicy"] != "pinned" || w.body["pluginVersion"] != float64(3) || !jsonDeepEqual(w.body["config"], map[string]any{"mode": "strict", "retries": 3})) {
			t.Fatal(w)
		}
		if writes == 2 && (w.body["bindingId"] != "b2" || w.body["versionPolicy"] != "latest" || w.body["pluginVersion"] != nil || w.body["config"] != nil) {
			t.Fatal(w)
		}
		return map[string]any{"key": "assistant", "appKey": "shop_beta", "configVersion": map[string]any{"id": fmt.Sprint("r", writes)}}
	}
	h.compare(path, DiffSummary{Changed: 1})
	if out := h.apply(path); writes != 2 || strings.Contains(out, "CANARY") {
		t.Fatal(writes, out)
	}
}

func TestManifestValidationPrecedesNotifierAndAppOnlySkipsLists(t *testing.T) {
	h := newManifestHarness(t)
	path := filepath.Join(t.TempDir(), "batch.yml")
	const batch = "type: Make.App\nkey: shop\nname: Shop\n---\ntype: Make.Agent\nkey: assistant\n"
	writeTestFile(t, path, []byte(batch+"properties: {plugins: [{pluginKey: demo, config: {password: CANARY}}]}\n"))
	var started []string
	opts := manifestOptions{afterValidation: func(name string) { started = append(started, name) }}
	for _, cmd := range []*cobra.Command{opts.diffCmd(), opts.applyCmd()} {
		cmd.SetArgs([]string{"-f", path})
		cmd.SilenceErrors = true
		if err := cmd.Execute(); err == nil || len(started) > 0 || len(h.calls) > 0 {
			t.Fatalf("preflight: %v %v", err, started)
		}
	}
	writeTestFile(t, path, []byte(batch))
	h.reply = func(w waveRequest) any {
		if w.path != "agent/v1/agent" || w.action != "GetResource" {
			t.Fatal("unexpected list", w.path, w.action)
		}
		return map[string]any{"key": "assistant", "appKey": "shop_beta", "prompt": "unmanaged"}
	}
	d := h.compare(path, DiffSummary{Unchanged: 1})
	if d.AppKey != "shop" || len(h.calls) != 2 {
		t.Fatal(d)
	}
}

func TestManifestDryRunExistingAgentWithNewSkill(t *testing.T) {
	h := newManifestHarness(t)
	path, _ := manifestSkillProject(t)
	s := &skillFixture{t: t}
	writeTestFile(t, path, []byte(skillYAML+`---
type: Make.Agent
appKey: shop
key: assistant
properties:
  prompt: hello
  plugins:
    - skillKey: refund_guide
    - pluginKey: known
      enabled: false
`))
	var previews []string
	h.reply = func(w waveRequest) any {
		if w.path == "agent/v1/plugin" {
			return s.reply(w)
		}
		if w.action != "GetResource" {
			if w.body["dryRun"] != true || w.body["pluginKey"] != nil || w.body["plugins"] != nil || w.body["expectedConfigVersionId"] != "r0" {
				t.Fatal("invalid preview", w)
			}
			previews = append(previews, w.path)
		}
		return json.RawMessage(`{"appKey":"shop_beta","key":"assistant","configVersion":{"id":"r0"},"plugins":[{"id":"known_id","pluginKey":"known","enabled":true}]}`)
	}
	out := h.apply(path, "--dry-run")
	if !strings.Contains(out, "awaiting Skill publication") || !slices.Equal(previews, []string{"agent/v1/agent", "agent/v1/agent/plugin-binding"}) || s.published != 0 {
		t.Fatal(previews, out)
	}
}

func TestManifestNonBusiness404DoesNotTriggerCreate(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"gateway HTML 404", "<html><body>404 Not Found</body></html>"},
		{"empty JSON 404", "{}"},
		{"incomplete envelope missing reason", `{"code":404,"msg":"not found"}`},
		{"wrong reason", `{"code":404,"msg":"route missing","data":{"reason":"route_not_found"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newManifestHarness(t)
			path := filepath.Join(t.TempDir(), "agent.yaml")
			writeTestFile(t, path, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  model: small\n"))
			created := 0
			h.reply = func(w waveRequest) any {
				if w.path == "agent/v1/agent" && w.action == "CreateResource" {
					created++
					return map[string]any{"key": "assistant", "appKey": "shop_beta"}
				}
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Status:     "404 Not Found",
					Header:     http.Header{"Content-Type": []string{"text/html"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}
			}
			if _, err := h.run("apply", path); err == nil {
				t.Fatalf("%s: expected error instead of falling into CreateAgent", tc.name)
			}
			if created != 0 {
				t.Fatalf("%s: CreateAgent called %d times on non-business 404", tc.name, created)
			}
		})
	}
}

func TestManifestRejectsTopLevelTyposWithoutFallingBackToProjectApp(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "apps", "dsl"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, appDSLPath), []byte("type: Make.App\nkey: local_app\nname: Local\n"))

	cases := []struct {
		name string
		yaml string
	}{
		{"appkey lowercase typo on Agent", "type: Make.Agent\nappkey: other_app\nkey: assistant\nproperties:\n  status: disabled\n"},
		{"appKey null on Agent", "type: Make.Agent\nappKey: null\nkey: assistant\nproperties:\n  status: disabled\n"},
		{"explicit empty appKey on Agent", "type: Make.Agent\nappKey: \"\"\nkey: assistant\nproperties:\n  status: disabled\n"},
		{"whitespace appKey on Agent", "type: Make.Agent\nappKey: \"   \"\nkey: assistant\nproperties:\n  status: disabled\n"},
		{"YAML null alias on Agent appKey", "properties:\n  description: &nil_val null\ntype: Make.Agent\nappKey: *nil_val\nkey: assistant\n"},
		{"YAML alias on Agent key", "type: Make.Agent\nappKey: &app_val shop\nkey: *app_val\nproperties: {}\n"},
		{"explicit empty appKey on Skill", "type: Make.AgentSkill\nappKey: \"\"\nkey: guide\nproperties:\n  path: ./guide.md\n"},
		{"unknown top-level field on Skill", "type: Make.AgentSkill\nextra: foo\nkey: guide\nproperties:\n  path: ./guide.md\n"},
		{"duplicate top-level key", "type: Make.Agent\nappKey: shop\nappKey: other\nkey: assistant\nproperties: {}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newManifestHarness(t)
			path := filepath.Join(root, "bad.yaml")
			writeTestFile(t, path, []byte(tc.yaml))
			for _, verb := range []string{"diff", "apply"} {
				if _, err := h.run(verb, path); err == nil {
					t.Fatalf("%s (%s): expected top-level validation error", tc.name, verb)
				}
				if len(h.calls) != 0 {
					t.Fatalf("%s (%s): expected 0 HTTP requests, got %d", tc.name, verb, len(h.calls))
				}
			}
		})
	}
}

func TestManifestRejectsDuplicateRemoteAgentAcrossProdAndBetaAliases(t *testing.T) {
	h := newManifestHarness(t)
	h.meta = func(app string) map[string]any {
		if app == "shop_beta" {
			return map[string]any{"key": "shop_beta", "meta": map[string]any{"appRole": "beta", "pairAppKey": "shop", "appID": "instance-shop"}}
		}
		return map[string]any{"key": app, "meta": map[string]any{"appRole": "prod", "pairAppKey": app + "_beta", "appID": "instance-" + app}}
	}
	path := filepath.Join(t.TempDir(), "dup.yaml")
	writeTestFile(t, path, []byte(`type: Make.Agent
appKey: shop
key: assistant
properties:
  description: first
---
type: Make.Agent
appKey: shop_beta
key: assistant
properties:
  description: second
`))
	writes := 0
	h.reply = func(w waveRequest) any {
		if w.path == "agent/v1/agent" {
			writes++
		}
		return map[string]any{"key": "assistant", "appKey": "shop_beta"}
	}
	if _, err := h.run("apply", path); err == nil || !strings.Contains(err.Error(), "duplicate Make.Agent") {
		t.Fatalf("expected duplicate remote Agent error, got %v", err)
	}
	if writes != 0 {
		t.Fatalf("expected 0 Agent writes before duplicate rejection, got %d", writes)
	}
}

func TestManifestEnableRunsAfterBindingsAndStaysDisabledOnBindingFailure(t *testing.T) {
	t.Run("binding failure keeps disabled agent disabled", func(t *testing.T) {
		h := newManifestHarness(t)
		path := filepath.Join(t.TempDir(), "enable.yaml")
		writeTestFile(t, path, []byte(`type: Make.Agent
appKey: shop
key: assistant
properties:
  description: updated
  status: enabled
  model: large
  plugins:
    - pluginKey: tool_a
      state: absent
`))
		var sawEnable bool
		var actions []string
		h.reply = func(w waveRequest) any {
			switch {
			case w.path == "agent/v1/agent" && w.action == "GetResource":
				return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","description":"old","status":"disabled","configVersion":{"id":"rev0"},"plugins":[{"id":"m1","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}},{"id":"t1","pluginKey":"tool_a","enabled":true,"config":{}}]}`)
			case w.path == "agent/v1/agent" && w.action == "UpdateResource":
				actions = append(actions, "update-agent")
				if w.body["status"] == "enabled" {
					sawEnable = true
				}
				return map[string]any{"key": "assistant", "appKey": "shop_beta", "status": "disabled", "configVersion": map[string]any{"id": "rev1"}}
			case w.path == "agent/v1/agent/plugin-binding" && w.action == "UpdateResource":
				actions = append(actions, "patch-model")
				if w.body["expectedConfigVersionId"] != "rev1" {
					t.Fatalf("expected rev1, got %v", w.body["expectedConfigVersionId"])
				}
				return waveResponse(409, map[string]any{"reason": "config_version_conflict", "currentRevision": "rev9"}, true)
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}
		if _, err := h.run("apply", path); err == nil {
			t.Fatal("expected binding conflict failure")
		}
		if sawEnable {
			t.Fatal("agent was enabled before bindings succeeded")
		}
		if !slices.Equal(actions, []string{"update-agent", "patch-model"}) {
			t.Fatalf("unexpected action order: %v", actions)
		}
	})

	t.Run("enable runs last with chained revision after bindings succeed", func(t *testing.T) {
		h := newManifestHarness(t)
		path := filepath.Join(t.TempDir(), "enable-ok.yaml")
		writeTestFile(t, path, []byte(`type: Make.Agent
appKey: shop
key: assistant
properties:
  description: updated
  status: enabled
  model: large
`))
		var steps []string
		h.reply = func(w waveRequest) any {
			switch {
			case w.path == "agent/v1/agent" && w.action == "GetResource":
				return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","description":"old","status":"disabled","configVersion":{"id":"rev0"},"plugins":[{"id":"m1","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}}]}`)
			case w.path == "agent/v1/agent" && w.action == "UpdateResource":
				if w.body["status"] == "enabled" {
					if w.body["expectedConfigVersionId"] != "rev2" || w.body["description"] != nil {
						t.Fatalf("post-enable must carry rev2 and only status: %+v", w.body)
					}
					steps = append(steps, "enable-agent")
					return map[string]any{"key": "assistant", "appKey": "shop_beta", "status": "enabled", "configVersion": map[string]any{"id": "rev3"}}
				}
				if w.body["expectedConfigVersionId"] != "rev0" || w.body["status"] != nil {
					t.Fatalf("pre-binding scalar update must not enable agent: %+v", w.body)
				}
				steps = append(steps, "update-desc")
				return map[string]any{"key": "assistant", "appKey": "shop_beta", "status": "disabled", "configVersion": map[string]any{"id": "rev1"}}
			case w.path == "agent/v1/agent/plugin-binding" && w.action == "UpdateResource":
				if w.body["expectedConfigVersionId"] != "rev1" {
					t.Fatalf("expected rev1 for binding patch, got %v", w.body["expectedConfigVersionId"])
				}
				steps = append(steps, "patch-model")
				return map[string]any{"key": "assistant", "appKey": "shop_beta", "status": "disabled", "configVersion": map[string]any{"id": "rev2"}}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}
		h.apply(path)
		if !slices.Equal(steps, []string{"update-desc", "patch-model", "enable-agent"}) {
			t.Fatalf("unexpected execution order: %v", steps)
		}
	})
}

func TestManifestAndImperativeSecretGuardsZeroNetworkNoLeak(t *testing.T) {
	const canary = "sk-CANARY9876543210secret"
	assertNoSecretLeak := func(t *testing.T, label, stdout, stderr string, err error, forbidden ...string) {
		t.Helper()
		allOut := stdout + "\n" + stderr + "\n" + err.Error()
		for _, tok := range forbidden {
			if tok != "" && strings.Contains(allOut, tok) {
				t.Fatalf("%s: leaked secret token %q in stdout/stderr/error: stdout=%q stderr=%q err=%v", label, tok, stdout, stderr, err)
			}
		}
	}

	t.Run("manifest promptFile with secret canary makes zero requests and does not leak", func(t *testing.T) {
		h := newManifestHarness(t)
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "prompt.md"), []byte("Use API key "+canary+" to call backend."))
		path := filepath.Join(dir, "agent.yaml")
		writeTestFile(t, path, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  promptFile: ./prompt.md\n"))
		var stdout string
		var err error
		stderr := captureStderr(t, func() {
			stdout, err = h.run("apply", path)
		})
		if err == nil || len(h.calls) != 0 {
			t.Fatalf("expected local rejection with 0 requests, err=%v calls=%d", err, len(h.calls))
		}
		assertNoSecretLeak(t, "manifest promptFile", stdout, stderr, err, canary)
	})

	t.Run("imperative create/update/binding reject secret values and oversized/non-UTF8 prompt files with zero network", func(t *testing.T) {
		prevAfter := agentAfterValidation
		var notifyCount int
		agentAfterValidation = func(string) { notifyCount++ }
		t.Cleanup(func() { agentAfterValidation = prevAfter })

		dir := t.TempDir()
		secretPrompt := filepath.Join(dir, "secret.txt")
		writeTestFile(t, secretPrompt, []byte("Authorization: Bearer "+canary))
		multilinePrompt := filepath.Join(dir, "multiline-secret.txt")
		writeTestFile(t, multilinePrompt, []byte("Authorization: Bearer\n  CANARY987654\n"))
		multilineSkill := filepath.Join(dir, "multiline-skill")
		if err := os.MkdirAll(multilineSkill, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(multilineSkill, skillEntry), []byte("---\nname: demo-skill\ndescription: Demo\n---\n\n# Clean body\n"))
		writeTestFile(t, filepath.Join(multilineSkill, "attach.txt"), []byte("Authorization: Token\n  CANARY987654\n"))
		nonUTF8Prompt := filepath.Join(dir, "bad.bin")
		writeTestFile(t, nonUTF8Prompt, []byte{0xff, 0xfe, 0x00, 0x01})
		oversizedPrompt := filepath.Join(dir, "huge.txt")
		writeTestFile(t, oversizedPrompt, bytes.Repeat([]byte("a"), 32769))

		cases := []struct {
			args      []string
			forbidden []string
		}{
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt-file", secretPrompt}, []string{canary}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt-file", multilinePrompt}, []string{"CANARY987654"}},
			{[]string{"skill", "push", multilineSkill, "--app", "shop", "--dry-run"}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt-file", nonUTF8Prompt}, nil},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt-file", oversizedPrompt}, nil},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"note":"Bearer ` + canary + `"}}]`}, []string{canary}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"endpoint":"https://demo.invalid/callback?token=CANARY987654"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"endpoint":"https://demo.invalid/callback?access_token=CANARY987654"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"endpoint":"https://demo.invalid/callback?api-key=CANARY987654"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"dsn":"postgres://demo:CANARY987654@db.invalid/app"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"header":"Basic dTpw"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"header":"Basic dTo/"}}]`}, []string{"dTo/"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"header":"Basic dTo+"}}]`}, []string{"dTo+"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"header":"Basic dTo="}}]`}, []string{"dTo="}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"header":"Basic OmE="}}]`}, []string{"OmE="}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"header":"Bearer abcde"}}]`}, []string{"abcde"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Bearer ClIeNt"}}]`}, []string{"ClIeNt"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Bearer SERVER"}}]`}, []string{"SERVER"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Bearer ACCESS"}}]`}, []string{"ACCESS"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Bearer\n  CANARY987654"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Bearer\r\n  CANARY987654"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Bearer \nCANARY987654"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Authorization: Bearer\n  CANARY987654"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Authorization: Token\n  CANARY987654"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Authorization: \" Token CANARY987654\""}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Authorization: Token \"\n  CANARY987654\""}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Authorization: Bearer \"\n  CANARY987654\""}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Bearer \"+CANARY987654\""}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"curl -H \"Authorization: Token \"CANARY987654"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"curl -H \"Authorization: Token \"` + "` echo CANARY987654`" + `"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"curl -H \"Authorization: Bearer ${TOKEN}\"` + "` echo CANARY987654`" + `"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Use Bearer ` + "`CANARY987654`" + `"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"SELECT 'Authorization: Basic '||'dTpw'"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"SELECT 'Authorization: Basic ' || 'dTpw'"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"SELECT 'Authorization: Basic '\n || 'dTpw'"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"=\"Authorization: Basic \"&\"dTpw\""}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"=\"Authorization: Basic \" & \"dTpw\""}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"=\"Authorization: Basic \"\n & \"dTpw\""}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"\"Authorization: Basic \" + \"dTpw\""}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"\"Authorization: Basic \"\n + \"dTpw\""}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"SELECT CONCAT('Authorization: Basic ', 'dTpw')"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"SELECT CONCAT('Authorization: Basic ' , 'dTpw')"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"'Authorization: Basic '. 'dTpw'"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"'Authorization: Basic '..'dTpw'"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"'Authorization: Basic '.. 'dTpw'"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"'Authorization: Basic ' .. 'dTpw'"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"=\"Authorization: Bearer ${TOKEN}\"&(\"CANARY987654\")"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"` + "```perl\\nmy $h = 'Authorization: Bearer ${TOKEN}'.\\n\\n('CANARY987654');\\n```" + `"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"'Authorization: Basic ' . +'dTpw'"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"'Authorization: Basic ' .\u00a0'dTpw'"}}]`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"SELECT 'Authorization: Basic ';"}}]`}, []string{"Authorization: Basic"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"'Bearer ' + 'CANARY987654'"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"expr":"'Bearer ' + ('CANARY987654')"}}]`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "Run ```curl -H \"Authorization: Token \"` echo CANARY987654` \"$url\"``` now."}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "Run ```curl -H \"Authorization: Bearer ${TOKEN}\"` echo CANARY987654` \"$url\"``` now."}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "Use ``Bearer ` CANARY987654 ` ``."}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `Authorization: Token ${TOKEN}）CANARY987654`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `Use Bearer ${TOKEN}:CANARY987654`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `SELECT 'Authorization: Basic '||'dTpw'`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `SELECT 'Authorization: Basic ' || 'dTpw'`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "SELECT 'Authorization: Basic '\n || 'dTpw'"}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `="Authorization: Basic "&"dTpw"`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `="Authorization: Basic " & "dTpw"`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "=\"Authorization: Basic \"\n  & \"dTpw\""}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `"Authorization: Basic " + "dTpw"`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "\"Authorization: Basic \"\n  + \"dTpw\""}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `SELECT CONCAT('Authorization: Basic ', 'dTpw')`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `SELECT CONCAT('Authorization: Basic ' , 'dTpw')`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `'Authorization: Basic '. 'dTpw'`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `'Authorization: Basic ' . 'dTpw'`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `'Authorization: Basic '..'dTpw'`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `'Authorization: Basic '.. 'dTpw'`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `'Authorization: Basic ' .. 'dTpw'`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `="Authorization: Bearer ${TOKEN}"&("CANARY987654")`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `="Authorization: Bearer ${TOKEN}"&(("CANARY987654"))`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "```perl\nmy $h = 'Authorization: Bearer ${TOKEN}'.\n\n('CANARY987654');\n```"}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `'Authorization: Basic ' . +'dTpw'`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `'Authorization: Basic ' . (+('dTpw'))`}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "```perl\nmy $h = 'Authorization: Basic ' . # note\n  'dTpw';\n```"}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "'Authorization: Basic ' .\u00a0'dTpw'"}, []string{"dTpw"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "\"Authorization: Bearer ${TOKEN}\" +\u2028\"CANARY987654\""}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `'Bearer ' + 'CANARY987654'`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `'Bearer ' + ('CANARY987654')`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\" |\n  \"CANARY987654\""}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `curl "$url" -H "Authorization: Bearer ${TOKEN}";"CANARY987654"`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `Authorization: " Token CANARY987654"`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "Authorization: Token \"\n  CANARY987654\""}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "Authorization: Bearer \"\n  CANARY987654\""}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `Bearer "+CANARY987654"`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `curl -H "Authorization: Token "CANARY987654`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `curl -H "Authorization: Bearer "+CANARY987654`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `curl -H "Authorization: Bearer ${TOKEN}"CANARY987654`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "curl -H \"Authorization: Token \"` echo CANARY987654`"}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "curl -H \"Authorization: Bearer ${TOKEN}\"` echo CANARY987654`"}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `Authorization: Token ${TOKEN}]CANARY987654`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `Authorization: Token ${TOKEN})CANARY987654`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", `Authorization: Token ${TOKEN}}CANARY987654`}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "Use Bearer `CANARY987654`"}, []string{"CANARY987654"}},
			{[]string{"update", "demo", "--app", "shop", "--plugins-json", `[{"pluginKey":"custom","config":{"authHeader":"Bearer ClIeNt"}}]`}, []string{"ClIeNt"}},
			{[]string{"binding", "update", "demo", "--app", "shop", "--binding", "b1", "--config-json", `{"authHeader":"Bearer ClIeNt"}`}, []string{"ClIeNt"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "Authorization: Bearer $CANARY987654"}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "Authorization: Bearer <CANARY987654"}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "Authorization: Bearer {CANARY987654"}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--prompt", "Authorization: Bearer <tok>CANARY987654"}, []string{"CANARY987654"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"note":"password=123"}}]`}, []string{"password=123"}},
			{[]string{"create", "demo", "--app", "shop", "--model", "m", "--plugins-json", `[{"pluginKey":"custom","config":{"Bearer ` + canary + `":"ok"}}]`}, []string{canary}},
			{[]string{"create", "demo", "--app", "shop", "--model", canary}, []string{canary}},
			{[]string{"update", "demo", "--app", "shop", "--prompt-file", secretPrompt}, []string{canary}},
			{[]string{"update", "demo", "--app", "shop", "--model", canary}, []string{canary}},
			{[]string{"update", "demo", "--app", "shop", "--plugins-json", `[{"pluginKey":"custom","config":{"custom_auth":"` + canary + `"}}]`}, []string{canary}},
			{[]string{"binding", "update", "demo", "--app", "shop", "--binding", "b1", "--config-json", `{"endpoint":"https://u:` + canary + `@example.com"}`}, []string{canary}},
			{[]string{"binding", "update", "demo", "--app", "shop", "--binding", "b1", "--config-json", `{"endpoint":"https://demo.invalid/cb?access_token=CANARY987654"}`}, []string{"CANARY987654"}},
			{[]string{"binding", "update", "demo", "--app", "shop", "--binding", "b1", "--config-json", `{"token":null}`}, []string{"token"}},
		}
		for _, tc := range cases {
			notifyCount = 0
			hits := 0
			var stdout string
			var err error
			stderr := captureStderr(t, func() {
				stdout, err = runWave(t, func(w waveRequest) any {
					hits++
					return waveData()
				}, tc.args...)
			})
			if err == nil {
				t.Errorf("args %v: expected local rejection", tc.args)
				continue
			}
			if hits != 0 || notifyCount != 0 {
				t.Errorf("args %v: expected 0 network requests and notifyCount=0, got hits=%d notifyCount=%d", tc.args, hits, notifyCount)
			}
			assertNoSecretLeak(t, fmt.Sprintf("args %v", tc.args), stdout, stderr, err, tc.forbidden...)
		}
	})

	t.Run("declarative URL query params, postgres DSN, short Basic, secret map keys, and model secrets rejected with zero network", func(t *testing.T) {
		yamlCases := []struct {
			name      string
			body      string
			wantErr   string
			forbidden []string
		}{
			{"URL ?token= query param", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        endpoint: https://demo.invalid/cb?token=CANARY987654\n", "credentials are not allowed", []string{"CANARY987654"}},
			{"URL ?access_token= query param", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        endpoint: https://demo.invalid/cb?foo=1&access_token=CANARY987654\n", "credentials are not allowed", []string{"CANARY987654"}},
			{"URL ?api-key= query param", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        endpoint: https://demo.invalid/cb?api-key=CANARY987654\n", "credentials are not allowed", []string{"CANARY987654"}},
			{"postgres DSN userinfo", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        dsn: postgres://demo:CANARY987654@db.invalid/app\n", "credentials are not allowed", []string{"CANARY987654"}},
			{"short Basic dTpw credential", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        authHeader: Basic dTpw\n", "credentials are not allowed", []string{"dTpw"}},
			{"short Basic dTo/ trailing slash", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        authHeader: \"Basic dTo/\"\n", "credentials are not allowed", []string{"dTo/"}},
			{"short Basic dTo+ trailing plus", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        authHeader: \"Basic dTo+\"\n", "credentials are not allowed", []string{"dTo+"}},
			{"short Basic dTo= trailing eq", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        authHeader: \"Basic dTo=\"\n", "credentials are not allowed", []string{"dTo="}},
			{"short Basic OmE= leading colon", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        authHeader: \"Basic OmE=\"\n", "credentials are not allowed", []string{"OmE="}},
			{"short Bearer abcde", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        authHeader: \"Bearer abcde\"\n", "credentials are not allowed", []string{"abcde"}},
			{"structured Bearer ClIeNt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        authHeader: \"Bearer ClIeNt\"\n", "credentials are not allowed", []string{"ClIeNt"}},
			{"structured Bearer SERVER", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        authHeader: \"Bearer SERVER\"\n", "credentials are not allowed", []string{"SERVER"}},
			{"structured Bearer ACCESS", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        authHeader: \"Bearer ACCESS\"\n", "credentials are not allowed", []string{"ACCESS"}},
			{"multiline YAML Bearer credential in config", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        authHeader: |\n          Bearer\n          CANARY987654\n", "credentials are not allowed", []string{"CANARY987654"}},
			{"multiline YAML Authorization Token in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: |\n    Authorization: Token\n      CANARY987654\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"partial placeholder dollar secret in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"Authorization: Bearer $CANARY987654\"\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"unclosed angle placeholder in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"Authorization: Bearer <CANARY987654\"\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"unclosed brace placeholder in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"Authorization: Bearer {CANARY987654\"\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"triple-backtick shell backtick in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: |\n    Run ```curl -H \"Authorization: Token \"` echo CANARY987654` \"$url\"``` now.\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"double-backtick standalone Bearer in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: |\n    Use ``Bearer ` CANARY987654 ` ``.\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"unpaired CJK bracket suffix in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"Authorization: Token ${TOKEN}）CANARY987654\"\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"SQL concat Basic in config", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        expr: \"SELECT 'Authorization: Basic '||'dTpw'\"\n", "credentials are not allowed", []string{"dTpw"}},
			{"spaced SQL concat Basic in config", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        expr: \"SELECT 'Authorization: Basic ' || 'dTpw'\"\n", "credentials are not allowed", []string{"dTpw"}},
			{"spaced SQL concat Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"SELECT 'Authorization: Basic ' || 'dTpw'\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"multiline SQL concat Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: |\n    SELECT 'Authorization: Basic '\n      || 'dTpw'\n", "plaintext credential detected", []string{"dTpw"}},
			{"formula concat Basic in config", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        expr: '=\"Authorization: Basic \"&\"dTpw\"'\n", "credentials are not allowed", []string{"dTpw"}},
			{"spaced formula concat Basic in config", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        expr: '=\"Authorization: Basic \" & \"dTpw\"'\n", "credentials are not allowed", []string{"dTpw"}},
			{"spaced formula concat Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: '=\"Authorization: Basic \" & \"dTpw\"'\n", "plaintext credential detected", []string{"dTpw"}},
			{"multiline formula concat Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: |\n    =\"Authorization: Basic \"\n      & \"dTpw\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"plus concat Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: '\"Authorization: Basic \" + \"dTpw\"'\n", "plaintext credential detected", []string{"dTpw"}},
			{"multiline plus concat Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: |\n    \"Authorization: Basic \"\n      + \"dTpw\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"SQL CONCAT Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"SELECT CONCAT('Authorization: Basic ', 'dTpw')\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"spaced SQL CONCAT Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"SELECT CONCAT('Authorization: Basic ' , 'dTpw')\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"dot concat Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"'Authorization: Basic '. 'dTpw'\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"double-dot concat Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"'Authorization: Basic '..'dTpw'\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"right-spaced double-dot concat Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"'Authorization: Basic '.. 'dTpw'\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"spaced double-dot concat Basic in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"'Authorization: Basic ' .. 'dTpw'\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"parenthesized formula concat in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: '=\"Authorization: Bearer ${TOKEN}\"&(\"CANARY987654\")'\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"fenced blank-line dot paren concat in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: |\n    ```perl\n    my $h = 'Authorization: Bearer ${TOKEN}'.\n\n    ('CANARY987654');\n    ```\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"dot unary plus literal in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"'Authorization: Basic ' . +'dTpw'\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"fenced dot comment literal in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: |\n    ```perl\n    my $h = 'Authorization: Basic ' . # comment\n      'dTpw';\n    ```\n", "plaintext credential detected", []string{"dTpw"}},
			{"nbsp unicode whitespace dot literal in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"'Authorization: Basic ' .\u00a0'dTpw'\"\n", "plaintext credential detected", []string{"dTpw"}},
			{"multiline pipe literal in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: |\n    curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\" |\n      \"CANARY987654\"\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"Bearer literal plus concat in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"'Bearer ' + 'CANARY987654'\"\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"Bearer parenthesized literal plus concat in prompt", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  prompt: \"'Bearer ' + ('CANARY987654')\"\n", "plaintext credential detected", []string{"CANARY987654"}},
			{"semicolon Basic statement in config", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        expr: \"SELECT 'Authorization: Basic ';\"\n", "credentials are not allowed", []string{"Authorization: Basic"}},
			{"short password=123", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        note: \"password=123\"\n", "credentials are not allowed", []string{"password=123"}},
			{"secret-bearing dynamic map key", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: custom\n      config:\n        \"Bearer CANARY987654\": ok\n", "credentials are not allowed", []string{"CANARY987654"}},
			{"secret in properties.model", "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  model: " + canary + "\n", "plaintext credential detected", []string{canary}},
		}
		for _, tc := range yamlCases {
			t.Run(tc.name, func(t *testing.T) {
				h := newManifestHarness(t)
				p := filepath.Join(t.TempDir(), "agent.yaml")
				writeTestFile(t, p, []byte(tc.body))
				var stdout string
				var err error
				stderr := captureStderr(t, func() {
					stdout, err = h.run("apply", p)
				})
				if err == nil || len(h.calls) != 0 {
					t.Fatalf("%s: expected 0 requests and error, err=%v calls=%d", tc.name, err, len(h.calls))
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("%s: expected error containing %q, got %v", tc.name, tc.wantErr, err)
				}
				assertNoSecretLeak(t, tc.name, stdout, stderr, err, tc.forbidden...)
			})
		}

		// 对照正例：移除凭据并保留普通英文、CommonMark 未配对反引号、Markdown 围栏代码块、合法代码变量拼接及紧凑 Shell 命令，确认零误报。
		h := newManifestHarness(t)
		p := filepath.Join(t.TempDir(), "clean-agent.yaml")
		cleanPrompt := strings.Join([]string{
			"Service already uses bearer auth and requires a bearer token. Write `` literally, then use `Authorization: Bearer ${TOKEN}`. Run `curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\"&&echo ok`.",
			"Send \"Authorization: Bearer ${TOKEN}\". [Next](#next)",
			"+ 先设置 \"Authorization: Bearer ${TOKEN}\"",
			"+ 发送请求",
			"1.  Example",
			"",
			"    ```javascript",
			"    headers.set('authorization', 'Bearer ' + $accessToken);",
			"    headers.set('authorization', 'Bearer ' + (accessToken));",
			"    const prefix = 'Bearer ';",
			"    ```",
			"",
			"| Name | Example |",
			"| --- | --- |",
			"| Auth | \"Authorization: Bearer ${TOKEN}\" |",
			"",
			"```sh",
			"printf ok",
			"```",
		}, "\n")
		indentedPrompt := "    " + strings.ReplaceAll(cleanPrompt, "\n", "\n    ")
		writeTestFile(t, p, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  model: small\n  description: Basic setup guide for bearer auth\n  prompt: |\n"+indentedPrompt+"\n  plugins:\n    - pluginKey: custom\n      config:\n        endpoint: https://demo.invalid/cb?mode=strict\n        note: Basic usage notes\n"))
		h.reply = func(w waveRequest) any {
			return map[string]any{"key": "assistant", "appKey": "shop_beta", "description": "Basic setup guide for bearer auth", "prompt": cleanPrompt + "\n", "configVersion": map[string]any{"id": "r0"}, "plugins": []any{
				map[string]any{"id": "m1", "pluginKey": "make_model", "enabled": true, "config": map[string]any{"modelKey": "small"}},
				map[string]any{"id": "c1", "pluginKey": "custom", "enabled": true, "config": map[string]any{"endpoint": "https://demo.invalid/cb?mode=strict", "note": "Basic usage notes"}},
			}}
		}
		h.compare(p, DiffSummary{Unchanged: 1})
	})

	t.Run("imperative project default app and explicit appRole run local precheck before Meta GetApp", func(t *testing.T) {
		projectDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(projectDir, "apps", "dsl"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(projectDir, appDSLPath), []byte("type: Make.App\nkey: shop\nname: Shop\n"))
		secretPrompt := filepath.Join(projectDir, "secret.txt")
		writeTestFile(t, secretPrompt, []byte("https://demo.invalid/cb?access_token=CANARY987654"))
		secretSkillDir := filepath.Join(projectDir, "bad-skill")
		if err := os.MkdirAll(secretSkillDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(secretSkillDir, skillEntry), []byte("---\nname: bad\ndescription: Bad\n---\n\nhttps://demo.invalid/cb?token=CANARY987654\n"))
		t.Chdir(projectDir)

		cases := [][]string{
			{"create", "demo", "--model", "m", "--prompt-file", secretPrompt},
			{"update", "demo", "--app", "shop", "--appRole", "prod", "--prompt-file", secretPrompt},
			{"binding", "update", "demo", "--binding", "b1", "--config-json", `{"endpoint":"https://demo.invalid/cb?token=CANARY987654"}`},
			{"skill", "push", secretSkillDir, "--dry-run"},
		}
		for _, args := range cases {
			hits := 0
			var stdout string
			var err error
			stderr := captureStderr(t, func() {
				stdout, err = runWave(t, func(w waveRequest) any {
					hits++
					return map[string]any{}
				}, args...)
			})
			if err == nil {
				t.Errorf("args %v: expected local precheck rejection before Meta lookup", args)
				continue
			}
			if hits != 0 {
				t.Errorf("args %v: made %d HTTP requests (Meta GetApp must not run before local precheck)", args, hits)
			}
			assertNoSecretLeak(t, fmt.Sprintf("default-app args %v", args), stdout, stderr, err, "CANARY987654")
		}
	})
}

func TestManifestRouting404RequiresListAgentsConfirmation(t *testing.T) {
	t.Run("platform routing 404/not_found stops when ListAgents fails", func(t *testing.T) {
		h := newManifestHarness(t)
		path := filepath.Join(t.TempDir(), "agent.yaml")
		writeTestFile(t, path, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  model: small\n"))
		created := 0
		h.reply = func(w waveRequest) any {
			switch {
			case w.path == "agent/v1/agent" && w.action == "GetResource":
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":404,"msg":"请求的资源操作不存在","data":{"reason":"not_found"}}`)),
				}
			case w.path == "agent/v1/agent" && w.action == "ListResources":
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":404,"msg":"请求的资源操作不存在","data":{"reason":"not_found"}}`)),
				}
			case w.path == "agent/v1/agent" && w.action == "CreateResource":
				created++
				return map[string]any{"key": "assistant", "appKey": "shop_beta"}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}
		if _, err := h.run("apply", path); err == nil || !strings.Contains(err.Error(), "cannot confirm agent") {
			t.Fatalf("expected absence confirmation failure, got %v", err)
		}
		if created != 0 {
			t.Fatalf("CreateAgent called %d times despite failed ListAgents", created)
		}
	})

	t.Run("GetAgent 404/not_found stops when ListAgents finds existing agent", func(t *testing.T) {
		h := newManifestHarness(t)
		path := filepath.Join(t.TempDir(), "agent.yaml")
		writeTestFile(t, path, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  model: small\n"))
		created := 0
		h.reply = func(w waveRequest) any {
			switch {
			case w.path == "agent/v1/agent" && w.action == "GetResource":
				return waveResponse(404, nil, false)
			case w.path == "agent/v1/agent" && w.action == "ListResources":
				return []any{map[string]any{"key": "assistant", "appKey": "shop_beta", "name": "Assistant", "status": "enabled"}}
			case w.path == "agent/v1/agent" && w.action == "CreateResource":
				created++
				return map[string]any{"key": "assistant", "appKey": "shop_beta"}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}
		if _, err := h.run("apply", path); err == nil || !strings.Contains(err.Error(), "refusing to create") {
			t.Fatalf("expected refusal when ListAgents finds agent, got %v", err)
		}
		if created != 0 {
			t.Fatalf("CreateAgent called %d times despite ListAgents returning agent", created)
		}
	})

	t.Run("JSON 404 with missing msg or case-conflicting reason/Reason stops before ListAgents or CreateAgent", func(t *testing.T) {
		arr257 := "[" + strings.Repeat("0,", 256) + "0]"
		deep18 := strings.Repeat(`{"a":`, 17) + `{}` + strings.Repeat(`}`, 17)
		var nested129 strings.Builder
		nested129.WriteByte('{')
		for i := range 129 {
			if i > 0 {
				nested129.WriteByte(',')
			}
			fmt.Fprintf(&nested129, `"p%03d":1`, i)
		}
		nested129.WriteByte('}')
		arr256 := "[" + strings.Repeat("0,", 255) + "0]"
		var nodes8226 strings.Builder
		nodes8226.WriteByte('{')
		for i := range 32 {
			if i > 0 {
				nodes8226.WriteByte(',')
			}
			fmt.Fprintf(&nodes8226, `"a%02d":%s`, i, arr256)
		}
		nodes8226.WriteByte('}')

		for _, tc := range []struct {
			name string
			body string
		}{
			{"missing msg field", `{"code":404,"data":{"reason":"not_found"}}`},
			{"case-conflicting reason and Reason", `{"code":404,"msg":"route missing","data":{"reason":"route_not_found","Reason":"not_found"}}`},
			{"extra root field in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found"},"extra":1}`},
			{"integer requestId in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","requestId":42}}`},
			{"empty requestId in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","requestId":""}}`},
			{"negative currentRevision in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","currentRevision":-1}}`},
			{"object currentRevision in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","currentRevision":{}}}`},
			{"array details in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","details":[]}}`},
			{"null details in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","details":null}}`},
			{"msg exceeding 4096 chars in 404 envelope", `{"code":404,"msg":"` + strings.Repeat("m", 4097) + `","data":{"reason":"not_found"}}`},
			{"details 65537 bytes in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"a":"` + strings.Repeat("a", 32768) + `","b":"` + strings.Repeat("b", 32754) + `"}}}`},
			{"details 257 array items in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"x":` + arr257 + `}}}`},
			{"details 32769 string chars in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"x":"` + strings.Repeat("s", 32769) + `"}}}`},
			{"details 129-char nested key in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"n":{"` + strings.Repeat("k", 129) + `":1}}}}`},
			{"details nesting depth 18 in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","details":` + deep18 + `}}`},
			{"details nested 129 properties in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"n":` + nested129.String() + `}}}`},
			{"details 8226 total nodes in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","details":` + nodes8226.String() + `}}`},
			{"details duplicate key in 404 envelope", `{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"a":1,"a":2}}}`},
			{"invalid UTF-8 in 404 envelope", "{\"code\":404,\"msg\":\"bad\xff\",\"data\":{\"reason\":\"not_found\"}}"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newManifestHarness(t)
				path := filepath.Join(t.TempDir(), "agent.yaml")
				writeTestFile(t, path, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  model: small\n"))
				listed, created := 0, 0
				h.reply = func(w waveRequest) any {
					switch w.action {
					case "GetResource":
						return &http.Response{
							StatusCode: http.StatusNotFound,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
						}
					case "ListResources":
						listed++
						return waveResponse(200, []any{}, false)
					case "CreateResource":
						created++
						return map[string]any{"key": "assistant", "appKey": "shop_beta"}
					default:
						return nil
					}
				}
				if _, err := h.run("apply", path); err == nil {
					t.Fatalf("%s: expected error", tc.name)
				}
				if listed != 0 || created != 0 {
					t.Fatalf("%s: expected 0 ListAgents and 0 CreateAgent calls, got listed=%d created=%d", tc.name, listed, created)
				}
			})
		}
	})

	t.Run("incomplete, non-200, oversized-pagination, or duplicate-key ListAgents responses refuse to trigger CreateAgent without leaking field names", func(t *testing.T) {
		badListResponses := []struct {
			name   string
			status int
			body   string
		}{
			{"minimal code-only 200", http.StatusOK, `{"code":200}`},
			{"null data without pagination", http.StatusOK, `{"code":200,"msg":"ok","data":null}`},
			{"empty data with non-zero total", http.StatusOK, `{"code":200,"msg":"ok","data":[],"pagination":{"page":1,"size":20,"total":1}}`},
			{"exact filter returned another agent", http.StatusOK, `{"code":200,"msg":"ok","data":[{"key":"other_agent","appKey":"shop_beta","name":"Other","status":"enabled"}],"pagination":{"page":1,"size":20,"total":1}}`},
			{"missing pagination", http.StatusOK, `{"code":200,"msg":"ok","data":[]}`},
			{"pagination size exceeds OpenAPI max 9007199254740991", http.StatusOK, `{"code":200,"msg":"ok","data":[],"pagination":{"page":1,"size":9007199254740992,"total":0}}`},
			{"list msg exceeds 4096 chars", http.StatusOK, `{"code":200,"msg":"` + strings.Repeat("m", 4097) + `","data":[],"pagination":{"page":1,"size":20,"total":0}}`},
			{"invalid UTF-8 in list response", http.StatusOK, "{\"code\":200,\"msg\":\"ok\xff\",\"data\":[],\"pagination\":{\"page\":1,\"size\":20,\"total\":0}}"},
			{"HTTP 202 Accepted with code 200", http.StatusAccepted, `{"code":200,"msg":"ok","data":[],"pagination":{"page":1,"size":20,"total":0}}`},
			{"HTTP 206 Partial Content with code 200", http.StatusPartialContent, `{"code":200,"msg":"ok","data":[],"pagination":{"page":1,"size":20,"total":0}}`},
			{"case-conflicting duplicate data/Data and total/Total fields", http.StatusOK, `{"code":200,"msg":"ok","data":[{"key":"assistant","appKey":"shop_beta"}],"Data":[],"pagination":{"page":1,"size":20,"total":1,"Total":0}}`},
			{"unexpected extra sensitive field must not echo in error", http.StatusOK, `{"code":200,"msg":"ok","data":[],"pagination":{"page":1,"size":20,"total":0},"Bearer CANARY987654":true}`},
		}
		for _, tc := range badListResponses {
			t.Run(tc.name, func(t *testing.T) {
				h := newManifestHarness(t)
				path := filepath.Join(t.TempDir(), "agent.yaml")
				writeTestFile(t, path, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  model: small\n"))
				created := 0
				h.reply = func(w waveRequest) any {
					switch w.action {
					case "GetResource":
						return waveResponse(404, nil, false)
					case "ListResources":
						return &http.Response{
							StatusCode: tc.status,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
						}
					case "CreateResource":
						created++
						return map[string]any{"key": "assistant", "appKey": "shop_beta"}
					default:
						t.Fatalf("unexpected request: %+v", w)
						return nil
					}
				}
				_, err := h.run("apply", path)
				if err == nil || !strings.Contains(err.Error(), "cannot confirm agent") {
					t.Fatalf("%s: expected list confirmation failure, got %v", tc.name, err)
				}
				if strings.Contains(err.Error(), "CANARY987654") {
					t.Fatalf("%s: unexpected response field name leaked into error: %v", tc.name, err)
				}
				var jsonErr bytes.Buffer
				oldOut := resolvedOutput
				resolvedOutput = outputJSON
				reportExecuteError(&jsonErr, err)
				resolvedOutput = oldOut
				if strings.Contains(jsonErr.String(), "CANARY987654") {
					t.Fatalf("%s: unexpected response field name leaked into JSON error: %s", tc.name, jsonErr.String())
				}
				if created != 0 {
					t.Fatalf("%s: CreateAgent called %d times on incomplete/contradictory list response", tc.name, created)
				}
			})
		}
	})

	t.Run("valid 404 with integer currentRevision and valid empty list at max safe size enters CreateAgent", func(t *testing.T) {
		h := newManifestHarness(t)
		path := filepath.Join(t.TempDir(), "agent.yaml")
		writeTestFile(t, path, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  model: small\n"))
		listed, created := 0, 0
		h.reply = func(w waveRequest) any {
			switch w.action {
			case "GetResource":
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":404,"msg":"missing","data":{"reason":"not_found","requestId":"req-ok","currentRevision":1,"details":{"field":"key"}}}`)),
				}
			case "ListResources":
				listed++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":200,"msg":"ok","data":[],"pagination":{"page":1,"size":9007199254740991,"total":0}}`)),
				}
			case "CreateResource":
				created++
				return map[string]any{"key": "assistant", "appKey": "shop_beta", "status": "disabled", "configVersion": map[string]any{"id": "v1"}}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}
		if _, err := h.run("apply", path); err != nil {
			t.Fatalf("expected valid 404 + empty list at max safe size to create agent, got %v", err)
		}
		if listed != 1 || created != 1 {
			t.Fatalf("expected listed=1 created=1, got listed=%d created=%d", listed, created)
		}
	})
}

func TestManifestPendingSkillValidationBeforePublish(t *testing.T) {
	t.Run("new Skill bound as pinned without pluginVersion fails across diff, dry-run, and apply with zero publishes", func(t *testing.T) {
		for _, mode := range []string{"diff", "dry-run", "apply"} {
			t.Run(mode, func(t *testing.T) {
				h := newManifestHarness(t)
				dir := t.TempDir()
				skillDir := filepath.Join(dir, "skills", "refund")
				if err := os.MkdirAll(skillDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: refund-guide\ndescription: Refund guide\n---\n\n# Guide\n"))
				path := filepath.Join(dir, "bundle.yaml")
				writeTestFile(t, path, []byte(`type: Make.AgentSkill
appKey: shop
key: refund_guide
properties:
  path: ./skills/refund
---
type: Make.Agent
appKey: shop
key: assistant
properties:
  model: small
  plugins:
    - skillKey: refund_guide
      versionPolicy: pinned
`))
				publishes := 0
				h.reply = func(w waveRequest) any {
					if w.path == "agent/v1/plugin" && (w.action == "CreateResource" || w.action == "UpdateResource") && w.body["dryRun"] == false {
						publishes++
					}
					t.Fatalf("unexpected agent API request before pending validation: %+v", w)
					return nil
				}
				var err error
				switch mode {
				case "diff":
					_, err = h.run("diff", path)
				case "dry-run":
					_, err = h.run("apply", path, "--dry-run")
				case "apply":
					_, err = h.run("apply", path)
				}
				if err == nil || !strings.Contains(err.Error(), "pluginVersion") {
					t.Fatalf("mode=%s: expected missing pluginVersion error, got %v", mode, err)
				}
				if publishes != 0 {
					t.Fatalf("mode=%s: expected 0 Skill publications, got %d", mode, publishes)
				}
				lockPath := filepath.Join(dir, ".make", "agent-skills.lock.json")
				if _, statErr := os.Stat(lockPath); !os.IsNotExist(statErr) {
					t.Fatalf("mode=%s: lock file must not be created on preflight failure", mode)
				}
			})
		}
	})

	t.Run("pending new Skill pushing Agent over 32 bindings fails across diff, dry-run, and apply with zero publishes", func(t *testing.T) {
		for _, mode := range []string{"diff", "dry-run", "apply"} {
			t.Run(mode, func(t *testing.T) {
				h := newManifestHarness(t)
				dir := t.TempDir()
				skillDir := filepath.Join(dir, "skills", "extra")
				if err := os.MkdirAll(skillDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: extra-skill\ndescription: Extra\n---\n\n# Extra\n"))
				var sb strings.Builder
				sb.WriteString("type: Make.AgentSkill\nappKey: shop\nkey: extra_skill\nproperties:\n  path: ./skills/extra\n---\n")
				sb.WriteString("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  model: small\n  plugins:\n")
				for i := 0; i < 31; i++ {
					fmt.Fprintf(&sb, "    - pluginKey: tool_%02d\n      config: {}\n", i)
				}
				sb.WriteString("    - skillKey: extra_skill\n      versionPolicy: latest\n")
				path := filepath.Join(dir, "too-many.yaml")
				writeTestFile(t, path, []byte(sb.String()))
				publishes := 0
				h.reply = func(w waveRequest) any {
					if w.path == "agent/v1/plugin" && w.body["dryRun"] == false {
						publishes++
					}
					t.Fatalf("unexpected agent API request when exceeding 32 bindings: %+v", w)
					return nil
				}
				var err error
				switch mode {
				case "diff":
					_, err = h.run("diff", path)
				case "dry-run":
					_, err = h.run("apply", path, "--dry-run")
				case "apply":
					_, err = h.run("apply", path)
				}
				if err == nil || !strings.Contains(err.Error(), "32") {
					t.Fatalf("mode=%s: expected max 32 bindings error, got %v", mode, err)
				}
				if publishes != 0 {
					t.Fatalf("mode=%s: expected 0 Skill publications, got %d", mode, publishes)
				}
				lockPath := filepath.Join(dir, ".make", "agent-skills.lock.json")
				if _, statErr := os.Stat(lockPath); !os.IsNotExist(statErr) {
					t.Fatalf("mode=%s: lock file must not be created on preflight failure", mode)
				}
			})
		}
	})

	t.Run("existing Agent at 32 bindings adding pending Skill fails before publish with zero lock changes", func(t *testing.T) {
		makeFullAgent := func(count int) json.RawMessage {
			plugins := make([]map[string]any, 0, count)
			for i := 0; i < count; i++ {
				plugins = append(plugins, map[string]any{
					"id": fmt.Sprintf("b%02d", i), "pluginKey": fmt.Sprintf("tool_%02d", i), "enabled": true, "config": map[string]any{},
				})
			}
			b, _ := json.Marshal(map[string]any{
				"key": "assistant", "appKey": "shop_beta", "name": "assistant", "status": "disabled",
				"configVersion": map[string]any{"id": "rev0"}, "plugins": plugins,
			})
			return b
		}
		for _, mode := range []string{"diff", "dry-run", "apply"} {
			t.Run(mode, func(t *testing.T) {
				h := newManifestHarness(t)
				dir := t.TempDir()
				skillDir := filepath.Join(dir, "skills", "extra")
				if err := os.MkdirAll(skillDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: extra-skill\ndescription: Extra\n---\n\n# Extra\n"))
				path := filepath.Join(dir, "full32.yaml")
				writeTestFile(t, path, []byte(`type: Make.AgentSkill
appKey: shop
key: extra_skill
properties:
  path: ./skills/extra
---
type: Make.Agent
appKey: shop
key: assistant
properties:
  plugins:
    - skillKey: extra_skill
      versionPolicy: latest
`))
				publishes := 0
				digest := strings.Repeat("a", 64)
				h.reply = func(w waveRequest) any {
					switch {
					case w.path == "agent/v1/plugin":
						if w.body["dryRun"] == false {
							publishes++
						}
						return map[string]any{
							"requestId": w.body["requestId"], "dryRun": true, "status": "ready", "sourceKind": "zip_upload", "warnings": []any{},
							"candidate": map[string]any{"name": "extra-skill", "description": "Extra", "size": 50, "package": map[string]any{"sourceType": "zip_upload", "entryPath": skillEntry, "manifestDigest": digest}},
						}
					case w.path == "agent/v1/agent" && w.action == "GetResource":
						return makeFullAgent(32)
					default:
						t.Fatalf("unexpected write request: %+v", w)
						return nil
					}
				}
				var err error
				switch mode {
				case "diff":
					_, err = h.run("diff", path)
				case "dry-run":
					_, err = h.run("apply", path, "--dry-run")
				case "apply":
					_, err = h.run("apply", path)
				}
				if err == nil || !strings.Contains(err.Error(), "32") {
					t.Fatalf("mode=%s: expected 32-binding capacity error, got %v", mode, err)
				}
				if publishes != 0 {
					t.Fatalf("mode=%s: expected 0 Skill publications, got %d", mode, publishes)
				}
				if _, statErr := os.Stat(filepath.Join(dir, ".make", "agent-skills.lock.json")); !os.IsNotExist(statErr) {
					t.Fatalf("mode=%s: lock file must not be written", mode)
				}
			})
		}

		// 对照正例：已有 31 个绑定 + 1 个新 Skill = 32，应成功完成发布与绑定。
		t.Run("existing 31 bindings plus 1 new Skill succeeds", func(t *testing.T) {
			h := newManifestHarness(t)
			dir := t.TempDir()
			skillDir := filepath.Join(dir, "skills", "extra")
			if err := os.MkdirAll(skillDir, 0o700); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: extra-skill\ndescription: Extra\n---\n\n# Extra\n"))
			path := filepath.Join(dir, "fit32.yaml")
			writeTestFile(t, path, []byte(`type: Make.AgentSkill
appKey: shop
key: extra_skill
properties:
  path: ./skills/extra
---
type: Make.Agent
appKey: shop
key: assistant
properties:
  plugins:
    - skillKey: extra_skill
      versionPolicy: latest
`))
			s := &skillFixture{t: t}
			patched := 0
			h.reply = func(w waveRequest) any {
				switch {
				case w.path == "agent/v1/plugin":
					return s.reply(w)
				case w.path == "agent/v1/agent" && w.action == "GetResource":
					return makeFullAgent(31)
				case w.path == "agent/v1/agent/plugin-binding" && w.action == "UpdateResource":
					patched++
					return makeFullAgent(32)
				default:
					t.Fatalf("unexpected request: %+v", w)
					return nil
				}
			}
			h.apply(path)
			if s.published != 1 || patched != 1 {
				t.Fatalf("expected published=1 patched=1, got published=%d patched=%d", s.published, patched)
			}
		})

		// 满 32 绑定时同批新增 + 删除各一条：真实有状态服务端模拟（dryRun 不改持久化状态、persisted+1>32 拒绝），
		// 验证两种声明顺序下 apply --dry-run（跳过依赖删除的远端新增预演）与正式 apply（先删后增）均通过。
		for _, order := range []string{"add-then-remove", "remove-then-add"} {
			t.Run("32 bindings swap "+order, func(t *testing.T) {
				h := newManifestHarness(t)
				path := filepath.Join(t.TempDir(), "swap.yaml")
				pluginsYAML := "    - pluginKey: tool_new\n      config: {}\n    - pluginKey: tool_00\n      state: absent\n"
				if order == "remove-then-add" {
					pluginsYAML = "    - pluginKey: tool_00\n      state: absent\n    - pluginKey: tool_new\n      config: {}\n"
				}
				writeTestFile(t, path, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n"+pluginsYAML))

				persistedCount := 32
				var dryActions, applyActions []string
				h.reply = func(w waveRequest) any {
					isDry, _ := w.body["dryRun"].(bool)
					switch {
					case w.path == "agent/v1/agent" && w.action == "GetResource":
						return makeFullAgent(persistedCount)
					case w.path == "agent/v1/agent/plugin-binding" && w.action == "DeleteResource":
						if isDry {
							dryActions = append(dryActions, "delete")
							return makeFullAgent(persistedCount - 1)
						}
						applyActions = append(applyActions, "delete")
						persistedCount--
						return makeFullAgent(persistedCount)
					case w.path == "agent/v1/agent/plugin-binding" && w.action == "UpdateResource":
						if persistedCount+1 > maxAgentPluginBindings {
							return waveResponse(400, map[string]string{"reason": "invalid_argument"}, false)
						}
						if isDry {
							dryActions = append(dryActions, "add")
							return makeFullAgent(persistedCount + 1)
						}
						applyActions = append(applyActions, "add")
						persistedCount++
						return makeFullAgent(persistedCount)
					default:
						t.Fatalf("unexpected request: %+v", w)
						return nil
					}
				}
				dryOut := h.apply(path, "--dry-run")
				if !slices.Equal(dryActions, []string{"delete"}) {
					t.Fatalf("order=%s dry-run: expected only delete dry-run (dependent add must stay local plan), got %v", order, dryActions)
				}
				if !strings.Contains(dryOut, "add binding tool_new (local plan only: depends on prior binding removal)") {
					t.Fatalf("order=%s dry-run output must explain dependent local plan, got:\n%s", order, dryOut)
				}
				if persistedCount != 32 {
					t.Fatalf("dry-run must not mutate persisted count, got %d", persistedCount)
				}
				h.apply(path)
				if !slices.Equal(applyActions, []string{"delete", "add"}) {
					t.Fatalf("order=%s apply: expected delete before add, got %v", order, applyActions)
				}
				if persistedCount != 32 {
					t.Fatalf("expected final persisted count 32, got %d", persistedCount)
				}
			})
		}

		// 容量充足时先声明新增、后声明删除：若新增在服务端失败，绝不能提前删除旧绑定。
		t.Run("capacity sufficient preserves declaration order when add fails", func(t *testing.T) {
			h := newManifestHarness(t)
			path := filepath.Join(t.TempDir(), "safe-order.yaml")
			writeTestFile(t, path, []byte(`type: Make.Agent
appKey: shop
key: assistant
properties:
  plugins:
    - pluginKey: new_tool
      config: {}
    - pluginKey: old_tool
      state: absent
`))
			deleted := 0
			added := 0
			h.reply = func(w waveRequest) any {
				switch {
				case w.path == "agent/v1/agent" && w.action == "GetResource":
					return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"r0"},"plugins":[{"id":"b0","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}},{"id":"b1","pluginKey":"old_tool","enabled":true,"config":{}}]}`)
				case w.path == "agent/v1/agent/plugin-binding" && w.action == "UpdateResource":
					added++
					return waveResponse(400, map[string]string{"reason": "invalid_argument"}, false)
				case w.path == "agent/v1/agent/plugin-binding" && w.action == "DeleteResource":
					deleted++
					return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"r1"},"plugins":[{"id":"b0","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}}]}`)
				default:
					t.Fatalf("unexpected request: %+v", w)
					return nil
				}
			}
			if _, err := h.run("apply", path); err == nil {
				t.Fatal("expected add failure")
			}
			if added != 1 || deleted != 0 {
				t.Fatalf("expected add attempted once and old_tool untouched (deleted=0), got added=%d deleted=%d", added, deleted)
			}
		})

		// 远端已有 Agent 缺少/非法的 configVersion.id 或 plugins 缺失/null 时，同批 Skill 必须在发布前被拦下，零发布零写锁。
		for _, tc := range []struct {
			name    string
			payload string
			wantErr string
		}{
			{
				name:    "missing configVersion.id",
				payload: `{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","plugins":[]}`,
				wantErr: "configVersion.id",
			},
			{
				name:    "whitespace configVersion.id",
				payload: `{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":" "},"plugins":[]}`,
				wantErr: "configVersion.id",
			},
			{
				name:    "embedded space configVersion.id",
				payload: `{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev 1"},"plugins":[]}`,
				wantErr: "configVersion.id",
			},
			{
				name:    "overlong configVersion.id",
				payload: `{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"` + strings.Repeat("r", 129) + `"},"plugins":[]}`,
				wantErr: "configVersion.id",
			},
			{
				name:    "null plugins",
				payload: `{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"r0"},"plugins":null}`,
				wantErr: "remote plugins list is missing",
			},
			{
				name:    "omitted plugins",
				payload: `{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"r0"}}`,
				wantErr: "remote plugins list is missing",
			},
		} {
			t.Run("batch with new Skill stops before publish on "+tc.name, func(t *testing.T) {
				h := newManifestHarness(t)
				dir := t.TempDir()
				skillDir := filepath.Join(dir, "skills", "guard")
				if err := os.MkdirAll(skillDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: guard-skill\ndescription: Guard\n---\n\n# Guard\n"))
				path := filepath.Join(dir, "guard.yaml")
				writeTestFile(t, path, []byte(`type: Make.AgentSkill
appKey: shop
key: guard_skill
properties:
  path: ./skills/guard
---
type: Make.Agent
appKey: shop
key: assistant
properties:
  plugins:
    - skillKey: guard_skill
      versionPolicy: latest
`))
				published := 0
				h.reply = func(w waveRequest) any {
					switch {
					case w.path == "agent/v1/plugin":
						if w.body["dryRun"] == false {
							published++
						}
						t.Fatalf("Skill must not be previewed or published before remote Agent preflight passes: %+v", w)
						return nil
					case w.path == "agent/v1/agent" && w.action == "GetResource":
						return json.RawMessage(tc.payload)
					default:
						t.Fatalf("unexpected request: %+v", w)
						return nil
					}
				}
				_, err := h.run("apply", path)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				if published != 0 {
					t.Fatalf("expected 0 Skill publishes, got %d", published)
				}
				if _, statErr := os.Stat(filepath.Join(dir, ".make", "agent-skills.lock.json")); !os.IsNotExist(statErr) {
					t.Fatal("lock file must not be created when remote Agent preflight fails")
				}
			})
		}

		// 多步写入时若第 1 步回执返回纯空白 configVersion.id，必须立即报错且不再发出第 2 步写入。
		t.Run("whitespace configVersion.id in step 1 receipt stops step 2", func(t *testing.T) {
			h := newManifestHarness(t)
			path := filepath.Join(t.TempDir(), "bad-receipt-rev.yaml")
			writeTestFile(t, path, []byte(`type: Make.Agent
appKey: shop
key: assistant
properties:
  description: updated
  plugins:
    - pluginKey: tool_a
      config: {}
`))
			writes := 0
			h.reply = func(w waveRequest) any {
				switch {
				case w.path == "agent/v1/agent" && w.action == "GetResource":
					return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","description":"old","status":"disabled","configVersion":{"id":"r0"},"plugins":[]}`)
				case w.path == "agent/v1/agent" && w.action == "UpdateResource":
					writes++
					return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","description":"updated","status":"disabled","configVersion":{"id":" "},"plugins":[]}`)
				case w.path == "agent/v1/agent/plugin-binding":
					t.Fatalf("must not issue step 2 after invalid step 1 configVersion.id: %+v", w)
					return nil
				default:
					t.Fatalf("unexpected request: %+v", w)
					return nil
				}
			}
			_, err := h.run("apply", path)
			if err == nil || !strings.Contains(err.Error(), "configVersion.id") || writes != 1 {
				t.Fatalf("expected invalid configVersion.id after step 1, got writes=%d err=%v", writes, err)
			}
		})

		// 新建 Agent 必须恰好包含 1 个启用的 model 插件：纯 Skill、禁用模型、普通工具加 Skill、禁用模型加普通工具、两个启用模型均须在发布 Skill 前拦下。
		for _, tc := range []struct {
			name        string
			agentProps  string
			pluginTypes map[string]string
		}{
			{
				name:       "skill only without model",
				agentProps: "  plugins:\n    - skillKey: first_skill\n      versionPolicy: latest\n",
			},
			{
				name:       "disabled make_model with skill",
				agentProps: "  plugins:\n    - pluginKey: make_model\n      enabled: false\n      config: {modelKey: small}\n    - skillKey: first_skill\n      versionPolicy: latest\n",
			},
			{
				name:        "toolset mcp_make with skill without model",
				agentProps:  "  plugins:\n    - pluginKey: mcp_make\n      config: {}\n    - skillKey: first_skill\n      versionPolicy: latest\n",
				pluginTypes: map[string]string{"mcp_make": "toolset"},
			},
			{
				name:        "disabled make_model with toolset mcp_make and skill",
				agentProps:  "  plugins:\n    - pluginKey: make_model\n      enabled: false\n      config: {modelKey: small}\n    - pluginKey: mcp_make\n      config: {}\n    - skillKey: first_skill\n      versionPolicy: latest\n",
				pluginTypes: map[string]string{"mcp_make": "toolset"},
			},
			{
				name:        "two enabled models via model shorthand and custom model plugin",
				agentProps:  "  model: small\n  plugins:\n    - pluginKey: custom_model\n      enabled: true\n      config: {}\n    - skillKey: first_skill\n      versionPolicy: latest\n",
				pluginTypes: map[string]string{"custom_model": "model"},
			},
		} {
			for _, mode := range []string{"diff", "dry-run", "apply"} {
				t.Run("create invalid enabled model count "+tc.name+" "+mode, func(t *testing.T) {
					h := newManifestHarness(t)
					dir := t.TempDir()
					skillDir := filepath.Join(dir, "skills", "first")
					if err := os.MkdirAll(skillDir, 0o700); err != nil {
						t.Fatal(err)
					}
					writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: first-skill\ndescription: First\n---\n\n# First\n"))
					path := filepath.Join(dir, "nomodel.yaml")
					writeTestFile(t, path, []byte("type: Make.AgentSkill\nappKey: shop\nkey: first_skill\nproperties:\n  path: ./skills/first\n---\ntype: Make.Agent\nappKey: shop\nkey: fresh_agent\nproperties:\n"+tc.agentProps))
					published := 0
					created := 0
					digest := strings.Repeat("a", 64)
					h.reply = func(w waveRequest) any {
						switch {
						case w.path == "agent/v1/plugin" && w.action == "GetResource":
							key := fmt.Sprint(w.body["key"])
							ptype, ok := tc.pluginTypes[key]
							if !ok {
								t.Fatalf("unexpected GetPlugin %q", key)
							}
							return map[string]any{"key": key, "type": ptype, "version": 1}
						case w.path == "agent/v1/plugin":
							if w.body["dryRun"] == false {
								published++
							}
							return map[string]any{
								"requestId": w.body["requestId"], "dryRun": true, "status": "ready", "sourceKind": "zip_upload", "warnings": []any{},
								"candidate": map[string]any{"name": "first-skill", "description": "First", "size": 50, "package": map[string]any{"sourceType": "zip_upload", "entryPath": skillEntry, "manifestDigest": digest}},
							}
						case w.path == "agent/v1/agent" && w.action == "GetResource":
							return waveResponse(404, nil, false)
						case w.path == "agent/v1/agent" && w.action == "ListResources":
							return []any{}
						case w.path == "agent/v1/agent" && w.action == "CreateResource":
							created++
							return map[string]any{"key": "fresh_agent", "appKey": "shop_beta"}
						default:
							t.Fatalf("unexpected request: %+v", w)
							return nil
						}
					}
					var err error
					switch mode {
					case "diff":
						_, err = h.run("diff", path)
					case "dry-run":
						_, err = h.run("apply", path, "--dry-run")
					case "apply":
						_, err = h.run("apply", path)
					}
					if err == nil || !strings.Contains(err.Error(), "requires exactly one enabled model plugin") {
						t.Fatalf("mode=%s: expected enabled model count error, got %v", mode, err)
					}
					if published != 0 || created != 0 {
						t.Fatalf("mode=%s: expected published=0 created=0, got published=%d created=%d", mode, published, created)
					}
					if _, statErr := os.Stat(filepath.Join(dir, ".make", "agent-skills.lock.json")); !os.IsNotExist(statErr) {
						t.Fatalf("mode=%s: lock file must not be created", mode)
					}
				})
			}
		}

		// 新建 Agent 仅配置自定义 model 类型插件 + 新 Skill：经 GetPlugin 确认为 type=model 后正常发布并创建。
		t.Run("create with single custom model plugin and new Skill succeeds", func(t *testing.T) {
			h := newManifestHarness(t)
			dir := t.TempDir()
			skillDir := filepath.Join(dir, "skills", "custom")
			if err := os.MkdirAll(skillDir, 0o700); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: custom-skill\ndescription: Custom\n---\n\n# Custom\n"))
			path := filepath.Join(dir, "custom-model.yaml")
			writeTestFile(t, path, []byte(`type: Make.AgentSkill
appKey: shop
key: custom_skill
properties:
  path: ./skills/custom
---
type: Make.Agent
appKey: shop
key: fresh_agent
properties:
  plugins:
    - pluginKey: custom_model
      enabled: true
      config: {}
    - skillKey: custom_skill
      versionPolicy: latest
`))
			s := &skillFixture{t: t}
			created := 0
			h.reply = func(w waveRequest) any {
				switch {
				case w.path == "agent/v1/plugin" && w.action == "GetResource" && w.body["key"] == "custom_model":
					return map[string]any{"key": "custom_model", "type": "model", "version": 1}
				case w.path == "agent/v1/plugin":
					return s.reply(w)
				case w.path == "agent/v1/agent" && w.action == "GetResource":
					return waveResponse(404, nil, false)
				case w.path == "agent/v1/agent" && w.action == "ListResources":
					return []any{}
				case w.path == "agent/v1/agent" && w.action == "CreateResource":
					created++
					return map[string]any{"key": "fresh_agent", "appKey": "shop_beta", "configVersion": map[string]any{"id": "r1"}}
				default:
					t.Fatalf("unexpected request: %+v", w)
					return nil
				}
			}
			h.apply(path)
			if s.published != 1 || created != 1 {
				t.Fatalf("expected published=1 created=1, got published=%d created=%d", s.published, created)
			}
		})

		// 首次发布 Skill 显式/隐式固定至 version != 1 或提供非空 config：三种模式均在零网络发布前拒绝；固定 version=1（含隐式）允许通过。
		for _, tc := range []struct {
			name      string
			entryYAML string
			wantErr   string
		}{
			{
				name:      "explicit pinned v2",
				entryYAML: "    - skillKey: pin2_skill\n      versionPolicy: pinned\n      pluginVersion: 2\n",
				wantErr:   "starts at version 1",
			},
			{
				name:      "implicit pinned v2 without versionPolicy",
				entryYAML: "    - skillKey: pin2_skill\n      pluginVersion: 2\n",
				wantErr:   "starts at version 1",
			},
			{
				name:      "non-empty config on standard first-time Skill",
				entryYAML: "    - skillKey: pin2_skill\n      versionPolicy: latest\n      config: {mode: strict}\n",
				wantErr:   "accepts only an empty config object",
			},
		} {
			for _, mode := range []string{"diff", "dry-run", "apply"} {
				t.Run("first-time Skill rejected ("+tc.name+") in "+mode, func(t *testing.T) {
					h := newManifestHarness(t)
					dir := t.TempDir()
					skillDir := filepath.Join(dir, "skills", "pin2")
					if err := os.MkdirAll(skillDir, 0o700); err != nil {
						t.Fatal(err)
					}
					writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: pin2-skill\ndescription: Pin2\n---\n\n# Pin2\n"))
					path := filepath.Join(dir, "pin2.yaml")
					writeTestFile(t, path, []byte("type: Make.AgentSkill\nappKey: shop\nkey: pin2_skill\nproperties:\n  path: ./skills/pin2\n---\ntype: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  model: small\n  plugins:\n"+tc.entryYAML))
					h.reply = func(w waveRequest) any {
						t.Fatalf("expected 0 Agent/Skill requests for invalid first-time Skill (%s), got %+v", tc.name, w)
						return nil
					}
					var err error
					switch mode {
					case "diff":
						_, err = h.run("diff", path)
					case "dry-run":
						_, err = h.run("apply", path, "--dry-run")
					case "apply":
						_, err = h.run("apply", path)
					}
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("mode=%s case=%s: expected error containing %q, got %v", mode, tc.name, tc.wantErr, err)
					}
					if _, statErr := os.Stat(filepath.Join(dir, ".make", "agent-skills.lock.json")); !os.IsNotExist(statErr) {
						t.Fatalf("mode=%s case=%s: lock file must not be created", mode, tc.name)
					}
				})
			}
		}

		t.Run("first-time Skill pinned to version 1 succeeds in apply", func(t *testing.T) {
			h := newManifestHarness(t)
			dir := t.TempDir()
			skillDir := filepath.Join(dir, "skills", "pin1")
			if err := os.MkdirAll(skillDir, 0o700); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: pin1-skill\ndescription: Pin1\n---\n\n# Pin1\n"))
			path := filepath.Join(dir, "pin1.yaml")
			writeTestFile(t, path, []byte(`type: Make.AgentSkill
appKey: shop
key: pin1_skill
properties:
  path: ./skills/pin1
---
type: Make.Agent
appKey: shop
key: assistant
properties:
  plugins:
    - skillKey: pin1_skill
      versionPolicy: pinned
      pluginVersion: 1
`))
			s := &skillFixture{t: t}
			boundVersion := 0
			h.reply = func(w waveRequest) any {
				switch {
				case w.path == "agent/v1/plugin":
					return s.reply(w)
				case w.path == "agent/v1/agent" && w.action == "GetResource":
					return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"r0"},"plugins":[]}`)
				case w.path == "agent/v1/agent/plugin-binding" && w.action == "UpdateResource":
					if v, ok := w.body["pluginVersion"].(float64); ok {
						boundVersion = int(v)
					}
					return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"r1"},"plugins":[{"id":"b1","pluginKey":"skill_remote","enabled":true,"versionPolicy":"pinned","pluginVersion":1}]}`)
				default:
					t.Fatalf("unexpected request: %+v", w)
					return nil
				}
			}
			h.apply(path)
			if s.published != 1 || boundVersion != 1 {
				t.Fatalf("expected published=1 boundVersion=1, got published=%d boundVersion=%d", s.published, boundVersion)
			}
		})
	})

	t.Run("pending Skill binding violating OpenAPI maxProperties fails across diff, dry-run, and apply with zero publishes", func(t *testing.T) {
		var cfgLines strings.Builder
		for i := 0; i < 129; i++ {
			fmt.Fprintf(&cfgLines, "        k_%03d: %d\n", i, i)
		}
		for _, mode := range []string{"diff", "dry-run", "apply"} {
			t.Run(mode, func(t *testing.T) {
				h := newManifestHarness(t)
				dir := t.TempDir()
				skillDir := filepath.Join(dir, "skills", "bigcfg")
				if err := os.MkdirAll(skillDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: big-cfg\ndescription: Big\n---\n\n# Big\n"))
				path := filepath.Join(dir, "bigcfg.yaml")
				writeTestFile(t, path, []byte("type: Make.AgentSkill\nappKey: shop\nkey: big_cfg\nproperties:\n  path: ./skills/bigcfg\n---\ntype: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - skillKey: big_cfg\n      versionPolicy: latest\n      config:\n"+cfgLines.String()))
				h.reply = func(w waveRequest) any {
					t.Fatalf("expected 0 requests on config limit violation, got %+v", w)
					return nil
				}
				var err error
				switch mode {
				case "diff":
					_, err = h.run("diff", path)
				case "dry-run":
					_, err = h.run("apply", path, "--dry-run")
				case "apply":
					_, err = h.run("apply", path)
				}
				if err == nil || !strings.Contains(err.Error(), "maxProperties") {
					t.Fatalf("mode=%s: expected maxProperties error, got %v", mode, err)
				}
				if _, statErr := os.Stat(filepath.Join(dir, ".make", "agent-skills.lock.json")); !os.IsNotExist(statErr) {
					t.Fatalf("mode=%s: lock file must not be created", mode)
				}
			})
		}
	})

	t.Run("disabled Agent adding pending Skill and enabling previews bind before update status", func(t *testing.T) {
		h := newManifestHarness(t)
		dir := t.TempDir()
		skillDir := filepath.Join(dir, "skills", "order")
		if err := os.MkdirAll(skillDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: order-skill\ndescription: Order\n---\n\n# Order\n"))
		path := filepath.Join(dir, "order.yaml")
		writeTestFile(t, path, []byte(`type: Make.AgentSkill
appKey: shop
key: order_skill
properties:
  path: ./skills/order
---
type: Make.Agent
appKey: shop
key: assistant
properties:
  status: enabled
  plugins:
    - skillKey: order_skill
      versionPolicy: latest
`))
		digest := strings.Repeat("a", 64)
		h.reply = func(w waveRequest) any {
			switch {
			case w.path == "agent/v1/plugin":
				return map[string]any{
					"requestId": w.body["requestId"], "dryRun": true, "status": "ready", "sourceKind": "zip_upload", "warnings": []any{},
					"candidate": map[string]any{"name": "order-skill", "description": "Order", "size": 50, "package": map[string]any{"sourceType": "zip_upload", "entryPath": skillEntry, "manifestDigest": digest}},
				}
			case w.path == "agent/v1/agent" && w.action == "GetResource":
				return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev0"},"plugins":[]}`)
			case w.path == "agent/v1/agent" && w.action == "UpdateResource":
				if w.body["dryRun"] != true || w.body["status"] != "enabled" {
					t.Fatalf("unexpected dry-run update: %+v", w.body)
				}
				return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"enabled","configVersion":{"id":"rev0"},"plugins":[]}`)
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}
		diffOut, diffErr := h.run("diff", path, "--output", "json")
		if !errors.Is(diffErr, errDiffFound) {
			t.Fatalf("expected diff found, got %v", diffErr)
		}
		wantOrder := "bind order_skill (local plan only: awaiting Skill publication), update status"
		if !strings.Contains(diffOut, wantOrder) {
			t.Fatalf("diff must preview pending bind before update status, got:\n%s", diffOut)
		}
		dryOut := h.apply(path, "--dry-run")
		if !strings.Contains(dryOut, wantOrder) {
			t.Fatalf("dry-run must preview pending bind before update status, got:\n%s", dryOut)
		}
	})

	t.Run("mixed pending Skill before normal new plugin preserves identical order across diff, dry-run, and apply", func(t *testing.T) {
		h := newManifestHarness(t)
		dir := t.TempDir()
		skillDir := filepath.Join(dir, "skills", "mixed")
		if err := os.MkdirAll(skillDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(skillDir, skillEntry), []byte("---\nname: mixed-skill\ndescription: Mixed\n---\n\n# Mixed\n"))
		path := filepath.Join(dir, "mixed.yaml")
		writeTestFile(t, path, []byte(`type: Make.AgentSkill
appKey: shop
key: refund_guide
properties:
  path: ./skills/mixed
---
type: Make.Agent
appKey: shop
key: assistant
properties:
  status: enabled
  plugins:
    - skillKey: refund_guide
      versionPolicy: latest
    - pluginKey: ordinary_tool
      config: {}
`))
		s := &skillFixture{t: t}
		var applySeq []string
		rev := 0
		h.reply = func(w waveRequest) any {
			switch {
			case w.path == "agent/v1/plugin":
				return s.reply(w)
			case w.path == "agent/v1/agent" && w.action == "GetResource":
				return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev0"},"plugins":[{"id":"b0","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}}]}`)
			case w.path == "agent/v1/agent/plugin-binding" && w.action == "UpdateResource":
				if w.body["dryRun"] != true {
					applySeq = append(applySeq, "add:"+fmt.Sprint(w.body["pluginKey"]))
					rev++
				}
				return json.RawMessage(fmt.Sprintf(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev%d"},"plugins":[{"id":"b0","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}}]}`, rev))
			case w.path == "agent/v1/agent" && w.action == "UpdateResource":
				if w.body["dryRun"] != true {
					applySeq = append(applySeq, "status:"+fmt.Sprint(w.body["status"]))
					rev++
				}
				return json.RawMessage(fmt.Sprintf(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"enabled","configVersion":{"id":"rev%d"},"plugins":[{"id":"b0","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}}]}`, rev))
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}

		wantPreviewOrder := "bind refund_guide (local plan only: awaiting Skill publication), add binding ordinary_tool, update status"
		diffOut, diffErr := h.run("diff", path, "--output", "json")
		if !errors.Is(diffErr, errDiffFound) {
			t.Fatalf("expected diff found, got %v", diffErr)
		}
		if !strings.Contains(diffOut, wantPreviewOrder) {
			t.Fatalf("diff order mismatch, want %q in:\n%s", wantPreviewOrder, diffOut)
		}
		dryOut := h.apply(path, "--dry-run")
		if !strings.Contains(dryOut, wantPreviewOrder) {
			t.Fatalf("dry-run order mismatch, want %q in:\n%s", wantPreviewOrder, dryOut)
		}
		applyOut := h.apply(path)
		wantApplyOrder := []string{"add:skill_remote", "add:ordinary_tool", "status:enabled"}
		if !slices.Equal(applySeq, wantApplyOrder) {
			t.Fatalf("apply execution order mismatch: got %v, want %v (out=%s)", applySeq, wantApplyOrder, applyOut)
		}
		if !strings.Contains(applyOut, "add binding skill_remote, add binding ordinary_tool, update status") {
			t.Fatalf("apply detail mismatch, got:\n%s", applyOut)
		}
	})
}

func TestManifestLargeIntegerPrecisionDiffAndApply(t *testing.T) {
	const remoteID = "9007199254740992"
	const localID = "9007199254740993"
	h := newManifestHarness(t)
	path := filepath.Join(t.TempDir(), "bigint.yaml")
	writeTestFile(t, path, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: crm_sync\n      config:\n        externalId: "+localID+"\n"))

	var patchedRaw string
	h.reply = func(w waveRequest) any {
		switch {
		case w.path == "agent/v1/agent" && w.action == "GetResource":
			return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev1"},"plugins":[{"id":"b1","pluginKey":"crm_sync","enabled":true,"config":{"externalId":` + remoteID + `}}]}`)
		case w.path == "agent/v1/agent/plugin-binding" && w.action == "UpdateResource":
			patchedRaw = w.raw
			return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev2"},"plugins":[{"id":"b1","pluginKey":"crm_sync","enabled":true,"config":{"externalId":` + localID + `}}]}`)
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}

	diffOut, diffErr := h.run("diff", path, "--output", "json")
	if !errors.Is(diffErr, errDiffFound) {
		t.Fatalf("diff must detect 9007199254740993 vs 9007199254740992 drift, got err=%v out=%s", diffErr, diffOut)
	}
	if !strings.Contains(diffOut, `"status": "changed"`) {
		t.Fatalf("expected changed status in diff output, got: %s", diffOut)
	}

	h.apply(path)
	if !strings.Contains(patchedRaw, `"externalId":`+localID) {
		t.Fatalf("apply wire payload lost large integer precision: %s", patchedRaw)
	}

	t.Run("YAML preserves scientific notation, >uint64 integers, high-precision decimals, and nested arrays", func(t *testing.T) {
		h := newManifestHarness(t)
		p := filepath.Join(t.TempDir(), "numbers.yaml")
		writeTestFile(t, p, []byte(`type: Make.Agent
appKey: shop
key: assistant
properties:
  plugins:
    - pluginKey: calc
      config:
        decZero: 9007199254740993.0
        sciNum: 9007199254740993e0
        overU64: 18446744073709551617
        highPrec: 0.1234567890123456789
        nested:
          - 9007199254740993
          - 18446744073709551617
          - 0.1234567890123456789
`))
		var rawSent string
		h.reply = func(w waveRequest) any {
			switch {
			case w.path == "agent/v1/agent" && w.action == "GetResource":
				return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev1"},"plugins":[{"id":"b1","pluginKey":"calc","enabled":true,"config":{"decZero":9007199254740992,"sciNum":9007199254740992,"overU64":18446744073709551616,"highPrec":0.12345678901234568,"nested":[9007199254740992,18446744073709551616,0.12345678901234568]}}]}`)
			case w.path == "agent/v1/agent/plugin-binding" && w.action == "UpdateResource":
				rawSent = w.raw
				return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev2"},"plugins":[{"id":"b1","pluginKey":"calc","enabled":true,"config":{"decZero":9007199254740993.0,"sciNum":9007199254740993e0,"overU64":18446744073709551617,"highPrec":0.1234567890123456789,"nested":[9007199254740993,18446744073709551617,0.1234567890123456789]}}]}`)
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}
		if _, err := h.run("diff", p, "--output", "json"); !errors.Is(err, errDiffFound) {
			t.Fatalf("expected drift on rounded remote numbers, got %v", err)
		}
		h.apply(p)
		for _, want := range []string{
			`"decZero":9007199254740993.0`,
			`"sciNum":9007199254740993e0`,
			`"overU64":18446744073709551617`,
			`"highPrec":0.1234567890123456789`,
			`[9007199254740993,18446744073709551617,0.1234567890123456789]`,
		} {
			if !strings.Contains(rawSent, want) {
				t.Fatalf("wire payload missing exact literal %s: %s", want, rawSent)
			}
		}
	})

	t.Run("YAML rejects non-finite, malformed explicit tags, and merge-key/alias/binary type bypasses with zero requests", func(t *testing.T) {
		for _, badNum := range []string{".inf", "-.inf", ".nan", "!!int 1.5", "!!float .", "!!float .e5", "!!null 123", "!!int 0x-1", "!!int 08", "!!bool 123"} {
			h := newManifestHarness(t)
			p := filepath.Join(t.TempDir(), "bad-scalar.yaml")
			writeTestFile(t, p, []byte("type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n  plugins:\n    - pluginKey: calc\n      config:\n        val: "+badNum+"\n"))
			if _, err := h.run("apply", p); err == nil || len(h.calls) != 0 {
				t.Fatalf("invalid scalar %s must be rejected locally with 0 requests, err=%v calls=%d", badNum, err, len(h.calls))
			}
		}

		// 即使工程根存在 apps/dsl/app.yaml，YAML 合并键 / 别名 / 非字符串标签构造出的 Agent 清单也必须直接拒绝，绝不回退默认应用。
		for _, tc := range []struct {
			name string
			body string
		}{
			{
				name: "merge key with null appKey",
				body: "<<: {type: Make.Agent}\nkey: assistant\nappKey: null\nproperties:\n  status: disabled\n",
			},
			{
				name: "alias type",
				body: "meta:\n  kind: &k Make.Agent\ntype: *k\nkey: assistant\nappKey: null\nproperties:\n  status: disabled\n",
			},
			{
				name: "binary tag type",
				body: "type: !!binary TWFrZS5BZ2VudA==\nkey: assistant\nappKey: null\nproperties:\n  status: disabled\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newManifestHarness(t)
				dir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(dir, "apps", "dsl"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(dir, "apps", "dsl", "app.yaml"), []byte("type: Make.App\nkey: local_app\nname: Local\n"))
				p := filepath.Join(dir, "bypass.yaml")
				writeTestFile(t, p, []byte(tc.body))
				for _, verb := range []string{"diff", "apply"} {
					if _, err := h.run(verb, p); err == nil || len(h.calls) != 0 {
						t.Fatalf("%s (%s) must be rejected locally with 0 HTTP calls, err=%v calls=%d", tc.name, verb, err, len(h.calls))
					}
				}
			})
		}
	})

	t.Run("exported YAML explicit tags, overflow-like strings, and unquoted overflow numbers round-trip through real loadManifestsFromFile -> diff -> apply", func(t *testing.T) {
		remoteJSON := `{"key":"assistant","appKey":"shop_beta","name":"assistant","prompt":"p","runtimeKey":"run","status":"disabled","configVersion":{"id":"rev1"},"plugins":[{"id":"b1","pluginKey":"crm_sync","enabled":true,"config":{"externalId":9007199254740993,"decZero":9007199254740993.0,"sciNum":9007199254740993e0,"overU64":18446744073709551617,"highPrec":0.1234567890123456789,"hugeExp":1e400,"externalCode":"1e400","negCode":"-1e400","tinyCode":"1e-400","nested":[9007199254740993,18446744073709551617,0.1234567890123456789,"1e400"]}}]}`
		exportedYAML, err := runWave(t, func(w waveRequest) any {
			return json.RawMessage(remoteJSON)
		}, "export", "assistant", "--app", "shop_beta", "--output", "yaml")
		if err != nil {
			t.Fatal(err)
		}
		for _, wantLine := range []string{
			"overU64: !!int 18446744073709551617",
			"hugeExp: !!float 1e400",
			`externalCode: "1e400"`,
			`negCode: "-1e400"`,
			`tinyCode: "1e-400"`,
		} {
			if !strings.Contains(exportedYAML, wantLine) {
				t.Fatalf("exported YAML missing %q:\n%s", wantLine, exportedYAML)
			}
		}
		// 仅提取导出的 plugins: 段（截至下一个顶层键）原样拼回真实 Make.Agent 清单，并额外验证未加引号溢出数与显式字符串。
		var indented strings.Builder
		inPlugins := false
		itemPrefix := "    "
		for _, line := range strings.Split(strings.TrimRight(exportedYAML, "\n"), "\n") {
			if line == "plugins:" {
				inPlugins = true
				indented.WriteString("  plugins:\n")
				continue
			}
			if !inPlugins {
				continue
			}
			if line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "-") {
				break
			}
			if trimmed := strings.TrimLeft(line, " "); strings.HasPrefix(trimmed, "- ") && itemPrefix == "    " {
				itemPrefix = "  " + line[:len(line)-len(trimmed)]
			}
			indented.WriteString("  ")
			indented.WriteString(line)
			indented.WriteByte('\n')
		}
		if !inPlugins {
			t.Fatalf("exported YAML missing plugins section:\n%s", exportedYAML)
		}
		indented.WriteString(itemPrefix + "- pluginKey: overflow_check\n")
		indented.WriteString(itemPrefix + "  config:\n")
		indented.WriteString(itemPrefix + "    plainOverflow: 1e400\n")
		indented.WriteString(itemPrefix + "    plainNegOverflow: -1e400\n")
		indented.WriteString(itemPrefix + "    plainUnderflow: 1e-400\n")
		indented.WriteString(itemPrefix + "    quotedOverflow: \"1e400\"\n")
		indented.WriteString(itemPrefix + "    taggedStr: !!str 1e400\n")
		manifestYAML := "type: Make.Agent\nappKey: shop\nkey: assistant\nproperties:\n" + indented.String()
		p := filepath.Join(t.TempDir(), "roundtrip.yaml")
		writeTestFile(t, p, []byte(manifestYAML))

		// 直接经由真实清单入口 loadManifestsFromFile 解析（不绕过 apply.go）。
		loaded, err := loadManifestsFromFile(p)
		if err != nil {
			t.Fatalf("loadManifestsFromFile rejected exported YAML: %v", err)
		}
		if len(loaded) != 1 || loaded[0].Key != "assistant" {
			t.Fatalf("unexpected loaded manifests: %+v", loaded)
		}

		// 远端 crm_sync 保持旧值以触发 diff + apply，核验真实 wire JSON 载荷中的全部字面量与类型。
		h := newManifestHarness(t)
		var sentPayloads []string
		rev := 1
		h.reply = func(w waveRequest) any {
			switch {
			case w.path == "agent/v1/agent" && w.action == "GetResource":
				return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev1"},"plugins":[{"id":"b1","pluginKey":"crm_sync","enabled":true,"config":{"externalId":9007199254740992}}]}`)
			case w.path == "agent/v1/agent/plugin-binding" && w.action == "UpdateResource":
				sentPayloads = append(sentPayloads, w.raw)
				rev++
				return json.RawMessage(fmt.Sprintf(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev%d"},"plugins":[]}`, rev))
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}
		if _, diffErr := h.run("diff", p, "--output", "json"); !errors.Is(diffErr, errDiffFound) {
			t.Fatalf("expected diff found for exported YAML manifest, got %v", diffErr)
		}
		h.apply(p)
		if len(sentPayloads) != 2 {
			t.Fatalf("expected 2 binding mutations, got %d (%v)", len(sentPayloads), sentPayloads)
		}
		for _, want := range []string{
			`"externalId":9007199254740993`,
			`"decZero":9007199254740993.0`,
			`"sciNum":9007199254740993e0`,
			`"overU64":18446744073709551617`,
			`"highPrec":0.1234567890123456789`,
			`"hugeExp":1e400`,
			`"externalCode":"1e400"`,
			`"negCode":"-1e400"`,
			`"tinyCode":"1e-400"`,
			`[9007199254740993,18446744073709551617,0.1234567890123456789,"1e400"]`,
		} {
			if !strings.Contains(sentPayloads[0], want) {
				t.Fatalf("exported crm_sync payload missing %s: %s", want, sentPayloads[0])
			}
		}
		for _, want := range []string{
			`"plainOverflow":1e400`,
			`"plainNegOverflow":-1e400`,
			`"plainUnderflow":1e-400`,
			`"quotedOverflow":"1e400"`,
			`"taggedStr":"1e400"`,
		} {
			if !strings.Contains(sentPayloads[1], want) {
				t.Fatalf("overflow_check payload missing %s: %s", want, sentPayloads[1])
			}
		}

		// 远端完全匹配时，diff 必须判定为 unchanged（含 !!int 18446744073709551617、!!float 1e400 及导出字符串 "1e400"）。
		hSame := newManifestHarness(t)
		hSame.reply = func(w waveRequest) any {
			if w.path == "agent/v1/agent" && w.action == "GetResource" {
				return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev1"},"plugins":[{"id":"b1","pluginKey":"crm_sync","enabled":true,"config":{"externalId":9007199254740993,"decZero":9007199254740993.0,"sciNum":9007199254740993e0,"overU64":18446744073709551617,"highPrec":0.1234567890123456789,"hugeExp":1e400,"externalCode":"1e400","negCode":"-1e400","tinyCode":"1e-400","nested":[9007199254740993,18446744073709551617,0.1234567890123456789,"1e400"]}},{"id":"b2","pluginKey":"overflow_check","enabled":true,"config":{"plainOverflow":1e400,"plainNegOverflow":-1e400,"plainUnderflow":1e-400,"quotedOverflow":"1e400","taggedStr":"1e400"}}]}`)
			}
			t.Fatalf("unexpected request on unchanged round-trip: %+v", w)
			return nil
		}
		hSame.compare(p, DiffSummary{Unchanged: 1})
	})

	t.Run("mixed Make.Entity and Make.Agent YAML compares both numbers exactly", func(t *testing.T) {
		h := newManifestHarness(t)
		p := filepath.Join(t.TempDir(), "mixed_entity_agent.yaml")
		const mixed = `type: Make.App
key: shop
name: 商店
---
type: Make.Entity
key: orders
name: 订单
appKey: shop
properties:
  fields:
    - key: seq
      name: 序号
      type: Make.Field.Number
      properties:
        defaultValue: 9007199254740993
---
type: Make.Agent
key: assistant
appKey: shop
properties:
  plugins:
    - pluginKey: crm_sync
      config:
        overU64: !!int 18446744073709551617
`
		writeTestFile(t, p, []byte(mixed))
		h.reply = func(w waveRequest) any {
			switch {
			case w.path == "meta/v1/entity" && w.action == "ListResources":
				return []any{map[string]any{
					"key":  "orders",
					"name": "订单",
					"properties": map[string]any{
						"fields": []any{map[string]any{
							"key":        "seq",
							"name":       "序号",
							"type":       "Make.Field.Number",
							"properties": map[string]any{"defaultValue": json.Number("9007199254740993")},
						}},
					},
				}}
			case w.path == "meta/v1/relation" && w.action == "ListResources":
				return []any{}
			case w.path == "agent/v1/agent" && w.action == "GetResource":
				return json.RawMessage(`{"key":"assistant","appKey":"shop_beta","name":"assistant","status":"disabled","configVersion":{"id":"rev1"},"plugins":[{"id":"b1","pluginKey":"crm_sync","enabled":true,"config":{"overU64":18446744073709551617}}]}`)
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}
		h.compare(p, DiffSummary{Unchanged: 2})
		// float64 曾将这两个值都舍入到 9007199254740992，导致真实差异漏报。
		writeTestFile(t, p, []byte(strings.Replace(mixed, "9007199254740993", "9007199254740992", 1)))
		result := h.compare(p, DiffSummary{Unchanged: 1, Changed: 1})
		if len(result.Entities) != 1 || result.Entities[0].Status != diffChanged {
			t.Fatalf("only Entity should change: %+v", result)
		}
	})
}
