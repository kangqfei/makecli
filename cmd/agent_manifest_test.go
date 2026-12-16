// 进程内驱动真实 Cobra 和 API 客户端。按路径和 X-Make-Target 从公开契约选择请求 Schema。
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
		if err != nil || json.Unmarshal(data, &w.body) != nil || r.Method != http.MethodPost {
			t.Fatalf("bad request %s", w.path)
		}
		h.calls = append(h.calls, w)
		switch {
		case strings.HasPrefix(w.path, "agent/v1/"):
			path := strings.TrimPrefix(w.path, "agent/v1")
			if r.URL.RawQuery != "" || r.Header.Values("X-Dry-Run") != nil || r.Header.Get("X-Make-Agent-Capabilities") != api.PluginPackageV1 ||
				r.Header.Get("X-Make-App-Key") != w.body["appKey"] || !strings.HasSuffix(fmt.Sprint(w.body["appKey"]), "_beta") {
				t.Fatalf("unsafe Agent route: %s %s", w.path, w.action)
			}
			for k := range r.Header {
				if !slices.Contains([]string{"Content-Type", "Authorization", "X-Make-Target", "X-Make-Agent-Capabilities", "X-Make-Source", "X-Make-App-Key", "X-Tenant-Id", "Traceparent", "X-Log-Id"}, k) {
					t.Fatalf("unexpected header %s", k)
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
			if err := schema.Validate(w.body); err != nil {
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
	if out := h.apply(path, "--dry-run"); !strings.Contains(out, "local plan only") || len(h.calls) != 2 {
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
