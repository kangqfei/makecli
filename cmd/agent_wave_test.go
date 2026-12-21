// 使用进程内 RoundTripper 驱动真实 Cobra、应用解析和 API 序列化。
package cmd

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/qfeius/makecli/internal/api"
	"gopkg.in/yaml.v3"
)

type waveRequest struct {
	path, action string
	body         map[string]any
	raw          string
}

type waveTransport func(*http.Request) (*http.Response, error)

func (f waveTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func runWave(t *testing.T, reply func(waveRequest) any, args ...string) (string, error) {
	t.Helper()
	return runWaveWithStdin(t, nil, reply, args...)
}

func runWaveWithStdin(t *testing.T, stdin io.Reader, reply func(waveRequest) any, args ...string) (string, error) {
	t.Helper()
	agentCreateTestRoot(t, "https://example.invalid")
	prev := http.DefaultTransport
	defer func() { http.DefaultTransport = prev }()
	http.DefaultTransport = waveTransport(func(r *http.Request) (*http.Response, error) {
		w := waveRequest{path: strings.TrimPrefix(r.URL.Path, "/api/make/"), action: strings.TrimPrefix(r.Header.Get("X-Make-Target"), "MakeService.")}
		rawBytes, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, fmt.Errorf("read wave request body: %w", err)
		}
		w.raw = string(rawBytes)
		if err := json.Unmarshal(rawBytes, &w.body); err != nil {
			return nil, fmt.Errorf("decode wave request body: %w", err)
		}
		if r.Header.Get("X-Dry-Run") != "" || r.Method != "POST" {
			return nil, fmt.Errorf("wrong protocol: method=%s dryRun=%q", r.Method, r.Header.Get("X-Dry-Run"))
		}
		data := reply(w)
		if resp, ok := data.(*http.Response); ok {
			return resp, nil
		}
		if errVal, ok := data.(error); ok {
			return nil, errVal
		}
		return waveResponse(200, data, true), nil
	})
	cmd := newAgentCmd()
	cmd.SilenceErrors = true
	if stdin != nil {
		cmd.SetIn(stdin)
	}
	cmd.SetArgs(args)
	var err error
	out := captureStdout(t, func() { err = cmd.Execute() })
	return out, err
}

func waveResponse(code int, data any, ack bool) *http.Response {
	if code == 404 && data == nil {
		data = map[string]any{"reason": "not_found"}
	}
	env := map[string]any{"data": data, "code": code, "msg": "result"}
	if items, ok := data.([]any); ok {
		env["pagination"] = map[string]any{"page": 1, "size": 20, "total": len(items)}
	}
	b, _ := json.Marshal(env)
	r := &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b))}
	if ack {
		r.Header.Set("X-Make-Agent-Capabilities", api.PluginPackageV1)
	}
	return r
}

const waveAgent = `{"key":"demo","appKey":"shop","name":"Demo","prompt":"instructions","runtimeKey":"run","configVersion":{"id":"rev","version":3},"plugins":[{"id":"b","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small","extra":1}},{"id":"channel","pluginKey":"channel_webchat","enabled":true,"config":{"private":"canary","nested":[{"secret":"canary"}]},"bindingStatus":{"state":"active","deploymentReady":true},"secretFields":{"/private":{"configured":true,"maskedValue":"canary"}}},{"id":"f","pluginKey":"channel_feishu","enabled":true,"config":{},"bindingStatus":{"state":"pending","missing":["scope"],"feishuPublishState":"pending_config"}},{"id":"s","pluginKey":"my_skill","enabled":true,"config":{},"versionPolicy":"pinned","pluginVersion":2}]}`

func waveData() json.RawMessage { return json.RawMessage(waveAgent) }

func TestWaveTarget(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(appDSLPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(appDSLPath, []byte("key: shop\ntype: Make.App\nname: Shop\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args       []string
		pair, want string
		meta       bool
	}{
		{nil, "beta_shop", "beta_shop", true},
		{[]string{"--appRole", "prod"}, "", "shop", true},
		{nil, "", "", true},
		{[]string{"--app", "shop"}, "beta_shop", "shop", false},
		{[]string{"--app", "shop", "--appRole", "beta"}, "beta_shop", "", true},
		{[]string{"--app", "shop", "--appRole", "prod"}, "beta_shop", "shop", true},
	} {
		var meta, actual bool
		_, err := runWave(t, func(w waveRequest) any {
			if w.path == "meta/v1/app" {
				meta = true
				return map[string]any{"key": "shop", "meta": map[string]any{"appRole": "prod", "pairAppKey": tc.pair}}
			}
			actual = true
			if tc.want == "" || w.body["appKey"] != tc.want {
				t.Fatalf("unsafe target %+v", w)
			}
			return map[string]any{"key": "demo", "appKey": tc.want}
		}, append([]string{"info", "demo"}, tc.args...)...)
		if (err == nil) != (tc.want != "") || meta != tc.meta || actual != (tc.want != "") {
			t.Fatalf("%+v: %v meta=%v actual=%v", tc, err, meta, actual)
		}
	}
}

func TestWavePatch(t *testing.T) {
	for _, tc := range []struct {
		args   string
		action string
		want   string
	}{
		{"update demo --clear-description --dry-run --expected-version-id rev --request-id r", "UpdateResource", `{"key":"demo","appKey":"shop","description":"","expectedConfigVersionId":"rev","requestId":"r","dryRun":true}`},
		{"update demo --clear-prompt --plugins-json []", "UpdateResource", `{"key":"demo","appKey":"shop","prompt":"","plugins":[]}`},
		{"update demo --model new --request-id r", "UpdateResource", `{"appKey":"shop","agentKey":"demo","bindingId":"b","requestId":"r","expectedConfigVersionId":"rev","config":{"modelKey":"new","extra":1}}`},
		{"binding update demo --binding b --enabled=false --request-id r", "UpdateResource", `{"appKey":"shop","agentKey":"demo","bindingId":"b","enabled":false,"requestId":"r"}`},
		{"binding disable demo --plugin make_model --request-id r", "UpdateResource", `{"appKey":"shop","agentKey":"demo","bindingId":"b","enabled":false,"requestId":"r","expectedConfigVersionId":"rev"}`},
		{"binding enable demo --plugin make_model --request-id r", "UpdateResource", `{"appKey":"shop","agentKey":"demo","bindingId":"b","enabled":true,"requestId":"r","expectedConfigVersionId":"rev"}`},
		{"binding update demo --plugin make_model --enabled=false --request-id r", "UpdateResource", `{"appKey":"shop","agentKey":"demo","bindingId":"b","enabled":false,"requestId":"r","expectedConfigVersionId":"rev"}`},
		{"binding update demo --plugin my_skill --enabled=true --expected-version-id explicit --request-id r", "UpdateResource", `{"appKey":"shop","agentKey":"demo","bindingId":"s","enabled":true,"requestId":"r","expectedConfigVersionId":"explicit"}`},
		{"channel disable demo --channel webchat --request-id r", "UpdateResource", `{"appKey":"shop","agentKey":"demo","bindingId":"channel","enabled":false,"requestId":"r","expectedConfigVersionId":"rev"}`},
		{"channel disable demo --channel webchat --request-id r --expected-version-id explicit --dry-run", "UpdateResource", `{"appKey":"shop","agentKey":"demo","bindingId":"channel","enabled":false,"requestId":"r","expectedConfigVersionId":"explicit","dryRun":true}`},
		{"channel enable demo --channel webchat --request-id r --expected-version-id explicit --dry-run", "UpdateResource", `{"appKey":"shop","agentKey":"demo","pluginKey":"channel_webchat","enabled":true,"requestId":"r","expectedConfigVersionId":"explicit","dryRun":true}`},
		{"binding add demo --plugin new --request-id r --config-json {} --version 1 --version-policy pinned", "UpdateResource", `{"appKey":"shop","agentKey":"demo","pluginKey":"new","requestId":"r","config":{},"expectedConfigVersionId":"rev","versionPolicy":"pinned","pluginVersion":1}`},
		{"binding remove demo --plugin my_skill --dry-run --request-id r", "DeleteResource", `{"appKey":"shop","agentKey":"demo","pluginKey":"my_skill","requestId":"r","dryRun":true}`},
		{"delete demo --yes --expected-version-id rev", "DeleteResource", `{"key":"demo","appKey":"shop","expectedConfigVersionId":"rev"}`},
	} {
		writes := 0
		_, err := runWave(t, func(w waveRequest) any {
			if w.action == "GetResource" {
				return waveData()
			}
			writes++
			var want map[string]any
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			path := "agent/v1/agent"
			if want["agentKey"] != nil {
				path += "/plugin-binding"
			}
			if w.path != path || w.action != tc.action || !reflect.DeepEqual(want, w.body) {
				t.Errorf("%s: %+v", tc.args, w)
			}
			return waveData()
		}, append(strings.Fields(tc.args), "--app", "shop", "--output", "json")...)
		if err != nil || writes != 1 {
			t.Errorf("%s: %v writes=%d", tc.args, err, writes)
		}
	}
}

func TestWaveNoAccidentalWrites(t *testing.T) {
	for _, args := range []string{
		"update demo", "update demo --model a --name new", "update demo --description foo --clear-description",
		"binding add demo --plugin make_model", "binding update demo --plugin missing --enabled=false", "binding enable demo --plugin a --binding id",
		"channel enable demo --channel slack", "skill push demo --key existing", "binding add demo --plugin test --config-json {\"apiKey\":\"hidden\"}",
		"create demo --model small --plugins-json [{\"pluginKey\":\"make_model\",\"config\":{\"modelKey\":\"large\"}}]",
	} {
		_, err := runWave(t, func(w waveRequest) any {
			if w.action != "GetResource" {
				t.Fatalf("unexpected write %s", args)
			}
			return waveData()
		}, append(strings.Fields(args), "--app", "shop")...)
		if err == nil {
			t.Errorf("accepted %s", args)
		}
	}
	calls := 0
	_, err := runWave(t, func(w waveRequest) any {
		calls++
		return waveResponse(409, map[string]any{"reason": "config_version_conflict", "currentRevision": "rev2"}, true)
	}, "update", "demo", "--name", "x", "--app", "shop")
	if err == nil || !strings.Contains(err.Error(), "rev2") || calls != 1 {
		t.Fatalf("CAS %v calls=%d", err, calls)
	}
	prev := resolvedOutput
	resolvedOutput = outputJSON
	defer func() { resolvedOutput = prev }()
	var buf bytes.Buffer
	reportExecuteError(&buf, err)
	if !json.Valid(buf.Bytes()) || !strings.Contains(buf.String(), "currentRevision") {
		t.Fatal(buf.String())
	}
}

func TestWaveReadOnly(t *testing.T) {
	for _, args := range []string{"export demo --output json", "export demo --output yaml", "doctor demo --output json", "channel status demo --output json", "channel list demo --output table"} {
		out, err := runWave(t, func(w waveRequest) any {
			if w.action != "GetResource" && w.action != "ListResources" {
				t.Fatal("read triggered action", w.action)
			}
			switch w.path {
			case "agent/v1/runtime":
				return json.RawMessage(`[{"key":"run","meta":{"online":true}}]`)
			case "agent/v1/plugin":
				return json.RawMessage(`{"key":"my_skill","type":"skill","status":"available","version":2}`)
			default:
				return waveData()
			}
		}, append(strings.Fields(args), "--app", "shop")...)
		if err != nil || strings.Contains(out, "canary") {
			t.Fatalf("%s %s %v", args, out, err)
		}
		if strings.HasPrefix(args, "export") {
			for _, name := range []string{"bindingStatus", "configVersion", "secretFields", "appKey", "resolvedPluginVersion", "inputCapabilities"} {
				if strings.Contains(out, name) {
					t.Error(name)
				}
			}
			if !strings.Contains(out, "modelKey") {
				t.Error(out)
			}
		} else if !strings.Contains(out, "pending_config") || !strings.Contains(out, "scope") {
			t.Error(out)
		}
		if strings.HasPrefix(args, "doctor") && (!strings.Contains(out, "online") || !strings.Contains(out, "my_skill")) {
			t.Error(out)
		}
	}
}

func testSkillDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, skillEntry), []byte("---\nname: demo\ndescription: A test skill\n---\n# Test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWavePackage(t *testing.T) {
	dir := testSkillDir(t)
	for _, name := range []string{".env.dev", "private.pem", ".makeignore", "ignored.txt", "x.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("ignored.txt\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a, names, err := skillSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := skillSource(dir)
	if err != nil || a.Archive == "" || a.Archive != b.Archive || strings.Join(names, ",") != "SKILL.md,x.txt" {
		t.Fatalf("%v %v", names, err)
	}
	if err := os.Symlink(filepath.Join(dir, skillEntry), filepath.Join(dir, "link")); err == nil {
		if _, _, err := skillSource(dir); err == nil {
			t.Fatal("symlink accepted")
		}
	}
	for _, path := range []string{"../x", "a/../x", "/etc/passwd", "C:/bad", "a\\x", "a//b", ".git/config", "."} {
		if safePackagePath(path) == nil {
			t.Error(path)
		}
	}
	var limits packageLimits
	if limits.add("A", 1) != nil || limits.add("a", 1) == nil || limits.add("big", maxPackageFile+1) == nil || limits.add(skillEntry, maxSkillEntry+1) == nil {
		t.Fatal("limits")
	}
	limits = packageLimits{}
	for i := range 256 {
		if err := limits.add(fmt.Sprint(i), 0); err != nil {
			t.Fatal(err)
		}
	}
	if limits.add("extra", 0) == nil {
		t.Fatal("count limit")
	}
	limits = packageLimits{total: maxPackageTotal}
	if limits.add("extra", 1) == nil {
		t.Fatal("total limit")
	}
	for _, raw := range []string{"no frontmatter", "---\nname: Bad\ndescription: desc\n---\nbody", "---\nname: demo\ndescription: desc\n---\n", "---\nname: demo\ndescription: &a desc\n---\nbody"} {
		if validateMarkdown([]byte(raw)) == nil {
			t.Error(raw)
		}
	}
}

func TestWavePull(t *testing.T) {
	dir := t.TempDir()
	raw := []byte("---\nname: demo-skill\ndescription: Pull verification\n---\n\n# Demo\n")
	entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(raw), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
	pkg := &api.PluginPackage{
		SourceType:     "zip_upload",
		EntryPath:      skillEntry,
		ManifestDigest: computeManifestDigest([]api.FileEntry{entry}),
		Files:          []api.FileEntry{entry},
	}
	fetch := func(path string) (*api.PluginFile, error) {
		return &api.PluginFile{FileEntry: entry, Encoding: "base64", Content: base64.StdEncoding.EncodeToString(raw)}, nil
	}
	if err := installSkill(dir, false, pkg, fetch); err != nil {
		t.Fatal(err)
	}
	if installSkill(dir, false, pkg, fetch) == nil {
		t.Fatal("overwrote nonempty directory")
	}
	bad := func(path string) (*api.PluginFile, error) { f, _ := fetch(path); f.Content = "YmFk"; return f, nil }
	if installSkill(dir, true, pkg, bad) == nil {
		t.Fatal("SHA mismatch accepted")
	}
	data, err := os.ReadFile(filepath.Join(dir, skillEntry))
	if err != nil || !bytes.Equal(data, raw) {
		t.Fatal("previous target lost")
	}
	if err := installSkill(dir, true, pkg, fetch); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, skillEntry))
	if err != nil || st.Mode().Perm()&0111 != 0 {
		t.Fatal("executable output")
	}
}

func TestWavePush(t *testing.T) {
	dir := testSkillDir(t)
	files := []api.FileEntry{{Path: skillEntry, Size: 1, MediaType: "text/plain", Digest: strings.Repeat("a", 64)}}
	digest := computeManifestDigest(files)
	for _, mode := range []string{"dry", "noecho", "conflict", "create", "update", "unchanged", "md", "wrong-digest", "zero-version", "stale-version"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"skill", "push", dir, "--app", "shop", "--yes", "--request-id", "id"}
			if mode == "dry" {
				args = append(args, "--dry-run")
			}
			update := mode == "update" || mode == "unchanged" || mode == "stale-version"
			if update {
				args = append(args, "--key", "demo", "--expected-version", "2")
			}
			if mode == "md" {
				args[2] = filepath.Join(dir, skillEntry)
			}
			var first string
			var publish, status int
			out, err := runWave(t, func(w waveRequest) any {
				if w.path != "agent/v1/plugin" {
					t.Fatal(w.path)
				}
				if w.action == "GetResource" {
					return map[string]any{"key": "demo", "type": "skill", "version": 2, "package": map[string]any{"entryPath": skillEntry, "files": files, "manifestDigest": digest}}
				}
				id := w.body["requestId"].(string)
				pkg := map[string]any{"entryPath": skillEntry, "files": files, "manifestDigest": digest}
				if w.action == "StatusResource" {
					status++
				} else {
					source := w.body["source"].(map[string]any)
					if mode == "md" && source["kind"] != "markdown_upload" || mode != "md" && source["kind"] != "zip_upload" {
						t.Fatal("source")
					}
					if (w.action == "UpdateResource") != update || update && w.body["expectedVersion"] != float64(2) {
						t.Fatal(w.action)
					}
					if w.body["dryRun"] == true {
						first = id
						state := "ready"
						if mode == "conflict" {
							state = "conflict"
						}
						return waveResponse(200, map[string]any{"requestId": id, "dryRun": true, "sourceKind": source["kind"], "status": state, "candidate": map[string]any{"package": pkg}, "warnings": []any{map[string]string{"code": "security_caution", "message": "review"}}}, mode != "noecho")
					}
					publish++
					if id != "id" || first == "" || id == first || source["expectedManifestDigest"] != digest {
						t.Fatal("invalid publication")
					}
				}
				if mode == "wrong-digest" {
					pkg["manifestDigest"] = "bad"
				}
				version := 1
				switch mode {
				case "update":
					version = 3
				case "unchanged":
					version = 2
				case "zero-version":
					version = 0
				}
				return map[string]any{"requestId": id, "status": "published", "plugin": map[string]any{"key": "demo", "version": version, "type": "skill", "package": pkg}}
			}, args...)
			invalidReceipt := mode == "wrong-digest" || mode == "zero-version" || mode == "stale-version"
			if (err != nil) != (mode == "conflict" || mode == "noecho" || invalidReceipt) {
				t.Fatalf("%s %v", out, err)
			}
			switch {
			case mode == "dry" || mode == "noecho" || mode == "conflict":
				if publish != 0 || status != 0 {
					t.Fatal("write despite stop condition")
				}
			case invalidReceipt:
				if publish != 1 || status != 0 || !strings.Contains(err.Error(), "unexpected publication receipt") {
					t.Fatalf("invalid receipt: publish=%d status=%d err=%v", publish, status, err)
				}
			case publish != 1 || status != 1:
				t.Fatal("missing readback")
			}
		})
	}
}

func TestWavePluginFilesAndDelete(t *testing.T) {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))
	for _, tc := range []struct {
		args  string
		calls int
	}{
		{"plugin file sk SKILL.md", 2}, {"plugin file sk SKILL.md --version 3", 1},
		{"plugin info sk --expand files,usage", 1}, {"plugin usage sk", 1}, {"skill info sk --version 3", 1},
		{"skill delete sk --expected-version 3 --yes", 2}, {"skill list --owner-scope app --expand usage", 1},
	} {
		calls := 0
		out, err := runWave(t, func(w waveRequest) any {
			calls++
			if w.body["appKey"] != "shop" {
				t.Fatal("missing scope")
			}
			if w.path == "agent/v1/plugin/file" {
				if w.body["version"] != float64(3) || w.body["path"] != skillEntry {
					t.Fatal(w.body)
				}
				return map[string]any{"key": "sk", "version": 3, "path": skillEntry, "size": 3, "digestSha256": digest, "encoding": "utf8", "content": "abc"}
			}
			if w.path != "agent/v1/plugin" {
				t.Fatal(w.path)
			}
			switch w.action {
			case "ListResources":
				if w.body["filter"].(map[string]any)["expression"] != "type == 'skill' && ownerScope == 'app'" {
					t.Fatal(w.body)
				}
				return []any{}
			case "GetResource":
				if strings.HasPrefix(tc.args, "skill delete") && fmt.Sprint(w.body["expand"]) != "[usage]" {
					t.Fatal(w.body)
				}
				return map[string]any{"key": "sk", "type": "skill", "version": 3, "usage": map[string]any{"count": 1, "agents": []any{map[string]any{"key": "demo"}}, "impactDigest": digest}}
			case "DeleteResource":
				if calls != 2 || w.body["expectedImpactDigest"] != digest || w.body["expectedVersion"] != float64(3) || w.body["requestId"] == nil {
					t.Fatal(w.body)
				}
				return map[string]any{"key": "sk", "deletedVersion": 3}
			default:
				t.Fatal(w.action)
				return nil
			}
		}, append(strings.Fields(tc.args), "--app", "shop")...)
		if err != nil || calls != tc.calls || strings.HasPrefix(tc.args, "plugin file") && out != "abc" {
			t.Fatalf("%s: %s %v calls=%d", tc.args, out, err, calls)
		}
	}
}

func TestWaveExplicitBindingActions(t *testing.T) {
	for _, tc := range []struct {
		args    string
		actions []string
	}{
		{"binding info demo --binding channel", []string{"GetResource"}},
		{"binding verify demo --binding channel", []string{"StatusResource"}},
		{"channel verify demo --channel webchat", []string{"StatusResource"}},
		{"channel verify demo --binding channel", []string{"GetResource", "StatusResource"}},
		{"channel enable demo --channel webchat", []string{"UpdateResource"}},
		{"channel disable demo --channel webchat", []string{"UpdateResource"}},
	} {
		var gotActions []string
		out, err := runWave(t, func(w waveRequest) any {
			if w.path == "agent/v1/agent" && w.action == "GetResource" {
				return waveData()
			}
			gotActions = append(gotActions, w.action)
			if w.path != "agent/v1/agent/plugin-binding" || w.body["config"] != nil {
				t.Fatal(w)
			}
			if w.action == "UpdateResource" {
				if w.body["enabled"] != strings.Contains(tc.args, "enable") || w.body["pluginKey"] != "channel_webchat" && w.body["bindingId"] != "channel" {
					t.Fatal(w)
				}
				return waveData()
			}
			if w.body["bindingId"] != "channel" {
				t.Fatal(w)
			}
			return json.RawMessage(`{"id":"channel","pluginKey":"channel_webchat","config":{"secret":"canary"},"enabled":true,"bindingStatus":{"state":"active","deploymentReady":true}}`)
		}, append(strings.Fields(tc.args), "--app", "shop", "--output", "json")...)
		if err != nil || !slices.Equal(gotActions, tc.actions) || strings.HasPrefix(tc.args, "channel") && strings.Contains(out, "canary") {
			t.Fatalf("%s: err=%v actions=%v want=%v out=%s", tc.args, err, gotActions, tc.actions, out)
		}
	}
}

func TestWaveInfoExamples(t *testing.T) {
	for _, line := range strings.Split(newAgentInfoCmd().Example, "\n") {
		args := strings.Fields(line)
		if len(args) < 6 || strings.Join(args[:6], " ") != "makecli agent info poc_agent --app agent_poc" {
			t.Fatalf("unexpected info example %q", line)
		}
		calls := 0
		_, err := runWave(t, func(w waveRequest) any {
			calls++
			if w.action != "GetResource" || w.body["key"] != "poc_agent" || w.body["appKey"] != "agent_poc" {
				t.Fatal(w)
			}
			return w.body
		}, args[2:]...)
		if err != nil || calls != 1 {
			t.Fatalf("%s: calls=%d err=%v", line, calls, err)
		}
	}
}

func TestWaveAgentStatusOptions(t *testing.T) {
	for _, action := range []string{"enable", "disable"} {
		for _, dry := range []bool{true, false} {
			args := []string{action, "demo", "--app", "shop", "--output", "table"}
			want := map[string]any{"key": "demo", "appKey": "shop", "status": action + "d"}
			if dry {
				args = append(args, "--expected-version-id", "rev", "--request-id", "id", "--dry-run")
				want["expectedConfigVersionId"], want["requestId"], want["dryRun"] = "rev", "id", true
			}
			calls := 0
			out, err := runWave(t, func(w waveRequest) any {
				calls++
				if w.path != "agent/v1/agent" || w.action != "UpdateResource" || !reflect.DeepEqual(w.body, want) {
					t.Fatal(w)
				}
				return want
			}, args...)
			if err != nil || calls != 1 || strings.Contains(out, "Dry run") != dry || strings.Contains(out, "successfully") == dry {
				t.Fatalf("%v: %s calls=%d err=%v", args, out, calls, err)
			}
		}
	}
}

func TestWaveBindingRevisionRequired(t *testing.T) {
	for _, args := range []string{"binding update demo --plugin make_model --enabled=false", "binding disable demo --plugin make_model", "channel disable demo --channel webchat"} {
		_, err := runWave(t, func(w waveRequest) any {
			if w.action != "GetResource" {
				t.Fatalf("%s: unexpected write without revision", args)
			}
			return json.RawMessage(strings.Replace(waveAgent, `"id":"rev"`, `"id":""`, 1))
		}, append(strings.Fields(args), "--app", "shop")...)
		if err == nil || !strings.Contains(err.Error(), "configVersion.id") {
			t.Fatalf("%s: %v", args, err)
		}
	}
}

func TestWavePackageIgnoredSymlinks(t *testing.T) {
	dir := testSkillDir(t)
	outside := testSkillDir(t)
	if err := os.WriteFile(filepath.Join(dir, ".makeignore"), []byte("local_notes\nignored/\n!ignored/keep.txt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "ignored"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ignored", "keep.txt"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"local_notes", "node_modules", "ignored/link"} {
		if err := os.Symlink(outside, filepath.Join(dir, name)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	_, names, err := skillSource(dir)
	if err != nil || strings.Join(names, ",") != "SKILL.md,ignored/keep.txt" {
		t.Fatalf("unexpected archive %v: %v", names, err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "included")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := skillSource(dir); err == nil || !strings.Contains(err.Error(), "symlink rejected") {
		t.Fatalf("included symlink: %v", err)
	}
}

func TestWaveSwapSkillDirRollback(t *testing.T) {
	parent := t.TempDir()
	dest := filepath.Join(parent, "installed")
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dest, skillEntry)
	if err := os.WriteFile(file, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	// A missing stage makes the second rename fail after moving the original.
	if err := swapSkillDirFallback(filepath.Join(parent, "missing"), dest); err == nil {
		t.Fatal("missing stage accepted")
	}
	got, err := os.ReadFile(file)
	if err != nil || string(got) != "original" {
		t.Fatalf("rollback lost original: %q %v", got, err)
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 1 {
		t.Fatalf("leftover backup: %v %v", entries, err)
	}
}

func TestWaveBindingRevisionConflict(t *testing.T) {
	for _, args := range []string{"binding disable demo --plugin my_skill", "channel disable demo --channel webchat"} {
		reads, writes := 0, 0
		out, err := runWave(t, func(w waveRequest) any {
			if w.action == "GetResource" {
				reads++
				return waveData()
			}
			writes++
			if w.action != "UpdateResource" || w.body["expectedConfigVersionId"] != "rev" || w.body["bindingId"] == nil {
				t.Fatal(w)
			}
			return waveResponse(409, map[string]any{"reason": "config_version_conflict", "currentRevision": "rev2"}, true)
		}, append(strings.Fields(args), "--app", "shop")...)
		if err == nil || !strings.Contains(err.Error(), "rev2") || reads != 1 || writes != 1 || out != "" {
			t.Fatalf("%s: reads=%d writes=%d output=%q error=%v", args, reads, writes, out, err)
		}
	}
}

func TestWaveParentSymlinkAndSecretContentAndManifestDigestGuards(t *testing.T) {
	const canary = "sk-SKILLCANARY1234567890"

	t.Run("skill push rejects parent directory symlink", func(t *testing.T) {
		outside := testSkillDir(t)
		parent := t.TempDir()
		linkParent := filepath.Join(parent, "link-parent")
		if err := os.Symlink(filepath.Dir(outside), linkParent); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		target := filepath.Join(linkParent, filepath.Base(outside))
		if _, _, err := skillSource(target); err == nil || !strings.Contains(err.Error(), "symlink rejected") {
			t.Fatalf("expected parent symlink rejection for skillSource, got %v", err)
		}
	})

	t.Run("skill pull rejects parent directory symlink and preserves target", func(t *testing.T) {
		outsideParent := t.TempDir()
		outsideDest := filepath.Join(outsideParent, "existing")
		if err := os.Mkdir(outsideDest, 0o700); err != nil {
			t.Fatal(err)
		}
		origContent := []byte("keep-original-content")
		writeTestFile(t, filepath.Join(outsideDest, "keep.txt"), origContent)

		base := t.TempDir()
		linkParent := filepath.Join(base, "symparent")
		if err := os.Symlink(outsideParent, linkParent); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		raw := []byte("---\nname: demo-skill\ndescription: Pull test\n---\n\n# Demo\n")
		entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(raw), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
		pkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: computeManifestDigest([]api.FileEntry{entry}),
			Files:          []api.FileEntry{entry},
		}
		fetched := 0
		err := installSkill(filepath.Join(linkParent, "existing"), true, pkg, func(string) (*api.PluginFile, error) {
			fetched++
			return &api.PluginFile{FileEntry: entry, Encoding: "utf8", Content: string(raw)}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "symlink rejected") {
			t.Fatalf("expected parent symlink rejection on pull, got %v", err)
		}
		if fetched != 0 {
			t.Fatalf("expected 0 fetches before parent symlink rejection, got %d", fetched)
		}
		got, err := os.ReadFile(filepath.Join(outsideDest, "keep.txt"))
		if err != nil || !bytes.Equal(got, origContent) {
			t.Fatalf("outside directory was modified: %q %v", got, err)
		}
	})

	t.Run("skill pull rejects CWD and ancestor replacement via os.SameFile", func(t *testing.T) {
		parent := t.TempDir()
		child := filepath.Join(parent, "work")
		if err := os.Mkdir(child, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(child)

		raw := []byte("---\nname: demo-skill\ndescription: Pull test\n---\n\n# Demo\n")
		entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(raw), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
		pkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: computeManifestDigest([]api.FileEntry{entry}),
			Files:          []api.FileEntry{entry},
		}
		for _, badOut := range []string{".", "..", parent, child} {
			if err := installSkill(badOut, true, pkg, func(string) (*api.PluginFile, error) {
				return &api.PluginFile{FileEntry: entry, Encoding: "utf8", Content: string(raw)}, nil
			}); err == nil || !strings.Contains(err.Error(), "working directory") {
				t.Fatalf("pull --force into %q should be blocked, got %v", badOut, err)
			}
		}
	})

	t.Run("custom lock file rejects parent directory symlink", func(t *testing.T) {
		outside := t.TempDir()
		base := t.TempDir()
		linkParent := filepath.Join(base, "sym")
		if err := os.Symlink(outside, linkParent); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := loadSkillLock(filepath.Join(linkParent, "lock.json")); err == nil || !strings.Contains(err.Error(), "symlink rejected") {
			t.Fatalf("expected parent symlink rejection on loadSkillLock, got %v", err)
		}
	})

	t.Run("SKILL.md body and ordinary Skill files reject plaintext secrets with zero network and no canary leak", func(t *testing.T) {
		cases := []struct {
			name    string
			file    string
			content string
		}{
			{"SKILL.md body Bearer token", skillEntry, "---\nname: demo-skill\ndescription: Demo\n---\n\nUse Authorization: Bearer " + canary + "\n"},
			{"config.json API token", "config.json", `{"note":"` + canary + `"}`},
			{"script.sh password assignment", "script.sh", "#!/bin/sh\npassword=" + canary + "\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := testSkillDir(t)
				writeTestFile(t, filepath.Join(dir, tc.file), []byte(tc.content))
				hits := 0
				_, err := runWave(t, func(w waveRequest) any {
					hits++
					return map[string]any{}
				}, "skill", "push", dir, "--app", "shop", "--dry-run")
				if err == nil {
					t.Fatalf("%s: expected local secret rejection", tc.name)
				}
				if hits != 0 {
					t.Fatalf("%s: sent %d requests despite secret", tc.name, hits)
				}
				if strings.Contains(err.Error(), canary) {
					t.Fatalf("%s: canary leaked in error: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("skill pull rejects manifestDigest mismatch and invalid SKILL.md without modifying target", func(t *testing.T) {
		dest := t.TempDir()
		orig := []byte("original-intact")
		writeTestFile(t, filepath.Join(dest, "keep.txt"), orig)

		validSkill := []byte("---\nname: demo-skill\ndescription: Pull test\n---\n\n# Demo\n")
		entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(validSkill), Digest: fmt.Sprintf("%x", sha256.Sum256(validSkill))}

		// 1) 包级 manifestDigest 与文件列表不匹配（例如缺失部分文件）
		badDigestPkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: strings.Repeat("f", 64),
			Files:          []api.FileEntry{entry},
		}
		if err := installSkill(dest, true, badDigestPkg, func(string) (*api.PluginFile, error) {
			t.Fatal("must not fetch files when manifestDigest does not match manifest")
			return nil, nil
		}); err == nil || !strings.Contains(err.Error(), "manifest digest mismatch") {
			t.Fatalf("expected manifest digest mismatch error, got %v", err)
		}

		// 2) 下载得到的 SKILL.md 缺少合法 YAML frontmatter
		invalidMD := []byte("plain text without frontmatter")
		badEntry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(invalidMD), Digest: fmt.Sprintf("%x", sha256.Sum256(invalidMD))}
		badMDPkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: computeManifestDigest([]api.FileEntry{badEntry}),
			Files:          []api.FileEntry{badEntry},
		}
		if err := installSkill(dest, true, badMDPkg, func(string) (*api.PluginFile, error) {
			return &api.PluginFile{FileEntry: badEntry, Encoding: "utf8", Content: string(invalidMD)}, nil
		}); err == nil || !strings.Contains(err.Error(), "failed validation") {
			t.Fatalf("expected invalid SKILL.md rejection, got %v", err)
		}

		got, err := os.ReadFile(filepath.Join(dest, "keep.txt"))
		if err != nil || !bytes.Equal(got, orig) {
			t.Fatalf("original destination altered after rejected pull: %q %v", got, err)
		}
	})

	t.Run("skill pull blocks logical $PWD symlink pointing into real ancestor directory", func(t *testing.T) {
		realBase := t.TempDir()
		project := filepath.Join(realBase, "project")
		work := filepath.Join(project, "work")
		if err := os.MkdirAll(work, 0o700); err != nil {
			t.Fatal(err)
		}
		keepFile := filepath.Join(project, "keep.txt")
		writeTestFile(t, keepFile, []byte("must-survive"))

		linkBase := t.TempDir()
		linkCurrent := filepath.Join(linkBase, "current")
		if err := os.Symlink(work, linkCurrent); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Chdir(work)
		t.Setenv("PWD", linkCurrent)

		raw := []byte("---\nname: demo-skill\ndescription: Pull test\n---\n\n# Demo\n")
		entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(raw), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
		pkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: computeManifestDigest([]api.FileEntry{entry}),
			Files:          []api.FileEntry{entry},
		}
		fetched := 0
		err := installSkill(project, true, pkg, func(string) (*api.PluginFile, error) {
			fetched++
			return &api.PluginFile{FileEntry: entry, Encoding: "utf8", Content: string(raw)}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "working directory") {
			t.Fatalf("pull --force into real ancestor under logical $PWD should be blocked, got %v", err)
		}
		if fetched != 0 {
			t.Fatalf("expected 0 fetches, got %d", fetched)
		}
		got, readErr := os.ReadFile(keepFile)
		if readErr != nil || string(got) != "must-survive" {
			t.Fatalf("real ancestor directory was altered: %q %v", got, readErr)
		}
	})

	t.Run("skill pull rejects staging directory tampered during fetch without removing replacement", func(t *testing.T) {
		parent := t.TempDir()
		dest := filepath.Join(parent, "dest")
		if err := os.Mkdir(dest, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(dest, "keep.txt"), []byte("orig"))

		raw := []byte("---\nname: demo-skill\ndescription: Pull test\n---\n\n# Demo\n")
		entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(raw), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
		pkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: computeManifestDigest([]api.FileEntry{entry}),
			Files:          []api.FileEntry{entry},
		}
		var decoyPath string
		err := installSkill(dest, true, pkg, func(string) (*api.PluginFile, error) {
			entries, err := os.ReadDir(parent)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".skill-stage-") {
					stagePath := filepath.Join(parent, e.Name())
					movedPath := filepath.Join(parent, "moved-stage")
					if err := os.Rename(stagePath, movedPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(stagePath, 0o700); err != nil {
						t.Fatal(err)
					}
					decoyPath = filepath.Join(stagePath, "decoy.txt")
					writeTestFile(t, decoyPath, []byte("keep-decoy"))
					break
				}
			}
			return &api.PluginFile{FileEntry: entry, Encoding: "utf8", Content: string(raw)}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "staging directory changed") {
			t.Fatalf("expected staging directory identity rejection, got %v", err)
		}
		if got, rerr := os.ReadFile(filepath.Join(dest, "keep.txt")); rerr != nil || string(got) != "orig" {
			t.Fatalf("destination was modified: %q %v", got, rerr)
		}
		if decoyPath == "" {
			t.Fatal("staging directory not located during fetch")
		}
		if got, rerr := os.ReadFile(decoyPath); rerr != nil || string(got) != "keep-decoy" {
			t.Fatalf("cleanup removed tampered replacement directory instead of checking identity: %q %v", got, rerr)
		}
	})

	t.Run("skill pull requires explicit entryPath and accepts trailing spaces on frontmatter delimiters", func(t *testing.T) {
		raw := []byte("---   \nname: demo-skill\ndescription: Pull test\n---\t \n\n# Demo\n")
		entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(raw), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
		digest := computeManifestDigest([]api.FileEntry{entry})

		missingEntryPkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      "",
			ManifestDigest: digest,
			Files:          []api.FileEntry{entry},
		}
		if err := installSkill(filepath.Join(t.TempDir(), "out"), false, missingEntryPkg, func(string) (*api.PluginFile, error) {
			t.Fatal("must not fetch when entryPath is empty")
			return nil, nil
		}); err == nil || !strings.Contains(err.Error(), "entryPath") {
			t.Fatalf("expected missing entryPath error, got %v", err)
		}

		dest := filepath.Join(t.TempDir(), "ok")
		validPkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: digest,
			Files:          []api.FileEntry{entry},
		}
		if err := installSkill(dest, false, validPkg, func(string) (*api.PluginFile, error) {
			return &api.PluginFile{FileEntry: entry, Encoding: "utf8", Content: string(raw)}, nil
		}); err != nil {
			t.Fatalf("trailing spaces on frontmatter delimiters should be accepted: %v", err)
		}
		if _, _, err := skillSource(dest); err != nil {
			t.Fatalf("skillSource should also accept trailing spaces on frontmatter delimiters: %v", err)
		}
	})

	t.Run("imperative skillSource excludes default lock file, companion lock, and lock temp files", func(t *testing.T) {
		dir := testSkillDir(t)
		writeTestFile(t, filepath.Join(dir, "helper.txt"), []byte("hello"))
		makeDir := filepath.Join(dir, ".make")
		if err := os.MkdirAll(makeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(makeDir, "agent-skills.lock.json"), []byte(`{"version":1,"scopes":{}}`))
		writeTestFile(t, filepath.Join(makeDir, "agent-skills.lock.json.lock"), []byte(""))
		writeTestFile(t, filepath.Join(makeDir, ".agent-skills-TEMP123"), []byte(`{"version":1,"scopes":{}}`))

		src, files, err := skillSource(dir)
		if err != nil {
			t.Fatalf("skillSource failed: %v", err)
		}
		for _, f := range files {
			if strings.HasPrefix(f, ".make/") {
				t.Fatalf("default lock files must be excluded from skillSource file list: %v", files)
			}
		}
		rawZip, err := base64.StdEncoding.DecodeString(src.Archive)
		if err != nil {
			t.Fatal(err)
		}
		zr, err := zip.NewReader(bytes.NewReader(rawZip), int64(len(rawZip)))
		if err != nil {
			t.Fatal(err)
		}
		names := make(map[string]bool, len(zr.File))
		for _, f := range zr.File {
			names[f.Name] = true
		}
		if !names[skillEntry] || !names["helper.txt"] {
			t.Fatalf("expected skill files missing from zip: %+v", names)
		}
		if names[".make/agent-skills.lock.json"] || names[".make/agent-skills.lock.json.lock"] || names[".make/.agent-skills-TEMP123"] {
			t.Fatalf("default lock or temp lock files must be excluded from imperative skillSource zip: %+v", names)
		}

		// 同时覆盖大小写不敏感文件系统上的目录别名（如 .Make/）及自定义锁实际 ZIP 条目断言。
		upperDir := testSkillDir(t)
		upperMake := filepath.Join(upperDir, ".Make")
		if err := os.MkdirAll(upperMake, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(upperMake, "agent-skills.lock.json"), []byte(`{"version":1,"scopes":{}}`))
		writeTestFile(t, filepath.Join(upperMake, "agent-skills.lock.json.lock"), []byte(""))
		writeTestFile(t, filepath.Join(upperMake, ".agent-skills-CASE123"), []byte(`{"version":1,"scopes":{}}`))
		upperSrc, _, err := skillSource(upperDir)
		if err != nil {
			t.Fatalf("skillSource(.Make) failed: %v", err)
		}
		upperZip, err := base64.StdEncoding.DecodeString(upperSrc.Archive)
		if err != nil {
			t.Fatal(err)
		}
		uzr, err := zip.NewReader(bytes.NewReader(upperZip), int64(len(upperZip)))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range uzr.File {
			if strings.Contains(strings.ToLower(f.Name), ".make/") {
				t.Fatalf("case-variant .Make lock file leaked into zip: %s", f.Name)
			}
		}

		// 自定义锁路径位于包内时，同目录下的 .agent-skills-* 临时文件也必须排除，并直接解码实际 ZIP 断言。
		writeTestFile(t, filepath.Join(dir, "custom.lock.json"), []byte(`{"version":1,"scopes":{}}`))
		writeTestFile(t, filepath.Join(dir, "custom.lock.json.lock"), []byte(""))
		writeTestFile(t, filepath.Join(dir, ".agent-skills-CUSTOM999"), []byte(`{"version":1,"scopes":{}}`))
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
		customSrc, customFiles, err := skillSourceAt(root, ".", filepath.Join(dir, "custom.lock.json"))
		if err != nil {
			t.Fatalf("skillSourceAt failed: %v", err)
		}
		for _, f := range customFiles {
			if strings.Contains(f, "custom.lock") || strings.HasPrefix(f, ".agent-skills-") {
				t.Fatalf("custom lock or temp file leaked into file list: %v", customFiles)
			}
		}
		customZip, err := base64.StdEncoding.DecodeString(customSrc.Archive)
		if err != nil {
			t.Fatal(err)
		}
		czr, err := zip.NewReader(bytes.NewReader(customZip), int64(len(customZip)))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range czr.File {
			if strings.Contains(f.Name, "custom.lock") || strings.HasPrefix(f.Name, ".agent-skills-") {
				t.Fatalf("custom lock or temp file leaked into zip: %s", f.Name)
			}
		}

		// 包根使用大小写别名时（如 ./Package vs /.../package/custom.lock.json），在大小写不敏感卷上也必须排除自定义锁及临时文件。
		aliasBase := t.TempDir()
		realPkg := filepath.Join(aliasBase, "package")
		if err := os.Mkdir(realPkg, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(realPkg, skillEntry), []byte("---\nname: alias-skill\ndescription: Alias test\n---\n\n# Alias\n"))
		writeTestFile(t, filepath.Join(realPkg, "custom.lock.json"), []byte(`{"version":1,"scopes":{}}`))
		writeTestFile(t, filepath.Join(realPkg, "custom.lock.json.lock"), []byte(""))
		writeTestFile(t, filepath.Join(realPkg, ".agent-skills-ALIAS123"), []byte(`{"version":1,"scopes":{}}`))
		aliasPkg := filepath.Join(aliasBase, "Package")
		realInfo, rErr := os.Stat(realPkg)
		aliasInfo, aErr := os.Stat(aliasPkg)
		if rErr == nil && aErr == nil && os.SameFile(realInfo, aliasInfo) {
			aliasRoot, err := os.OpenRoot(aliasBase)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = aliasRoot.Close() }()
			aliasSrc, _, err := skillSourceAt(aliasRoot, "Package", filepath.Join(realPkg, "custom.lock.json"))
			if err != nil {
				t.Fatalf("skillSourceAt(Package alias) failed: %v", err)
			}
			aliasZip, err := base64.StdEncoding.DecodeString(aliasSrc.Archive)
			if err != nil {
				t.Fatal(err)
			}
			azr, err := zip.NewReader(bytes.NewReader(aliasZip), int64(len(aliasZip)))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range azr.File {
				if strings.Contains(f.Name, "custom.lock") || strings.HasPrefix(f.Name, ".agent-skills-") {
					t.Fatalf("custom lock or temp file leaked under case-aliased package root: %s", f.Name)
				}
			}
		}
	})

	t.Run("real repo Skill docs with natural-language bearer prose pass local validation while Bearer credentials and partial placeholders fail", func(t *testing.T) {
		for _, rel := range []string{
			"../skills/skills/make-app-auth/SKILL.md",
			"../skills/skills/make-app-service/SKILL.md",
			"../skills/skills/make-app-service",
		} {
			if _, err := os.Stat(rel); err != nil {
				t.Fatalf("expected pinned repo Skill fixture %s to exist: %v", rel, err)
			}
			if _, _, err := skillSource(rel); err != nil {
				t.Fatalf("repo Skill %s rejected by false positive: %v", rel, err)
			}
		}
		for _, refDoc := range []string{
			"../skills/skills/make-app-auth/references/service-fronted-mode.md",
			"../skills/skills/makedsl/references/DepartmentFieldDesign.md",
			"../skills/skills/makedsl/references/DataAPIDesign.md",
		} {
			raw, err := os.ReadFile(refDoc)
			if err != nil {
				t.Fatalf("expected pinned repo reference doc %s to exist: %v", refDoc, err)
			}
			if err := rejectSecretText(refDoc, string(raw)); err != nil {
				t.Fatalf("repo reference doc %s with Bearer placeholders rejected by false positive: %v", refDoc, err)
			}
		}
		cleanDir := testSkillDir(t)
		writeTestFile(t, filepath.Join(cleanDir, skillEntry), []byte("---\nname: auth-doc\ndescription: Auth notes\n---\n\nIf a Make file download requires a bearer token, or already uses bearer auth, send `Authorization: Bearer <JWT Token>`, `Authorization: Bearer ${TOKEN}`, `Authorization: Bearer {{TOKEN}}`, `curl -H \"Authorization: Bearer ${TOKEN}\"`, or `curl -H 'Authorization: Bearer <JWT Token>'`.\n"))
		if _, _, err := skillSource(cleanDir); err != nil {
			t.Fatalf("natural-language bearer documentation rejected: %v", err)
		}
		longVar129 := "MAKE_NAMESPACE_" + strings.Repeat("V", 114) // 129 chars
		angle257 := "<" + strings.Repeat("a", 64) + " " + strings.Repeat("b", 63) + " " + strings.Repeat("c", 63) + " " + strings.Repeat("d", 62) + ">"
		angle258 := "<" + strings.Repeat("a", 64) + " " + strings.Repeat("b", 63) + " " + strings.Repeat("c", 63) + " " + strings.Repeat("d", 63) + ">"
		if len(longVar129) != 129 || len(angle257) != 257 || len(angle258) != 258 {
			t.Fatalf("test fixture lengths wrong: var=%d a257=%d a258=%d", len(longVar129), len(angle257), len(angle258))
		}
		okPrompts := []string{
			"Service already uses bearer auth and requires a bearer token.",
			`curl -H "Authorization: Bearer ${TOKEN}"`,
			`curl -H 'Authorization: Bearer <JWT Token>'`,
			`curl -H "Authorization: Bearer {{TOKEN}}" -H "X-Foo: 1"`,
			"Send `Authorization: Bearer <JWT Token>`.",
			"发送 `Authorization: Bearer <JWT Token>`。",
			"请使用 `Authorization: Bearer ${TOKEN}`，然后继续。",
			"（Authorization: Token ${TOKEN}）然后继续。",
			"（Authorization: Bearer ${TOKEN}）然后继续。",
			"Use (Authorization: Bearer ${TOKEN}).",
			"Send (`Authorization: Bearer ${TOKEN}`).",
			`{"headers":{"Authorization":"Bearer ${TOKEN}"}}`,
			`{"headers":["Authorization: Bearer ${TOKEN}"]}`,
			"`{\"headers\":{\"Authorization\":\"Bearer ${TOKEN}\"}}`。",
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"|jq .`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" | jq .`,
			"curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\" |\n  jq .",
			"curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\"|\n  jq .",
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"&& echo ok`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"&&echo ok`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" && echo ok`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"|| echo fail`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"||echo fail`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" || echo fail`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"; echo ok`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}";echo ok`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" &`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" & echo ok`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" &echo ok`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"&echo ok`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" & (echo ok)`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" & 2>/dev/null echo ok`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" & (2>/dev/null echo ok)`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" &>/dev/null`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"&>/dev/null`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" &>2026.log`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" &>> 2026-12-17.log`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" &>./2026.log`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" &>> /tmp/out.log`,
			"curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\"\n./run.sh",
			"Send \"Authorization: Bearer ${TOKEN}\". Next step.",
			"Send \"Authorization: Bearer ${TOKEN}\". 接下来继续。",
			"Send \"Authorization: Bearer ${TOKEN}\". [Next](#next)",
			"Send \"Authorization: Bearer ${TOKEN}\". **Next step**",
			"Send \"Authorization: Bearer ${TOKEN}\".\n# Next",
			"Send \"Authorization: Bearer ${TOKEN}\".\n# Next\n\n`curl https://example.com`",
			"Send \"Authorization: Bearer ${TOKEN}\".\n1. Next step",
			"Send \"Authorization: Bearer ${TOKEN}\".\n- Next item",
			"Send \"Authorization: Bearer ${TOKEN}\".\n> Note",
			"Send \"Authorization: Bearer ${TOKEN}\".\n\n---\n\nNext step.",
			"Send \"Authorization: Bearer ${TOKEN}\".\n\n---\n\n\"Quoted prose.\"",
			"Send \"Authorization: Bearer ${TOKEN}\".\n\n| Key | Value |\n| --- | --- |\n| K | V |",
			"1.  Send \"Authorization: Bearer ${TOKEN}\".\n    ```sh\n    printf ok\n    ```",
			"- Send \"Authorization: Bearer ${TOKEN}\".\n  ```sh\n  printf ok\n  ```",
			"1) Send \"Authorization: Bearer ${TOKEN}\".\n   ~~~sh\n   printf ok\n   ~~~",
			"curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\"; # note\necho ok",
			"my $h = 'Authorization: Basic ' . +$encoded;",
			"+ 先设置 \"Authorization: Bearer ${TOKEN}\"\n+ 发送请求",
			"+ 先设置 \"Authorization: Bearer ${TOKEN}\"\n+ [Next](#next)",
			"+ First \"Authorization: Bearer ${TOKEN}\"\n+ Install",
			"1.  Example\n\n    + 先设置 \"Authorization: Bearer ${TOKEN}\"\n    + 发送请求",
			"1.  Example\n\n    Send \"Authorization: Bearer ${TOKEN}\".\n    # Next",
			"Send \"Authorization: Bearer ${TOKEN}\".\n\n```sh\nprintf ok\n```",
			"Send \"Authorization: Bearer ${TOKEN}\".\n```sh\nprintf ok\n```",
			"Send \"Authorization: Bearer ${TOKEN}\".\n\n`curl https://example.com`",
			"Send \"Authorization: Bearer ${TOKEN}\".\n\n## Next section",
			"| Name | Example |\n| --- | --- |\n| Auth | \"Authorization: Bearer ${TOKEN}\" |",
			"| Example | HTTP |\n| --- | --- |\n| \"Authorization: Bearer ${TOKEN}\" | 200 |",
			"| Example | HTTP |\n| --- | --- |\n| \"Authorization: Bearer ${TOKEN}\" |\n\n1. Next step",
			"| Name | Example |\n| --- | --- |\n| Auth | \"Authorization: Bearer ${TOKEN}\" |\n\n```sh\nprintf ok\n```",
			"| Name | Example |\n| --- | --- |\n| Auth | \"Authorization: Bearer ${TOKEN}\" |\n```sh\nprintf ok\n```",
			"1.  Example\n\n    | Name | Example |\n    | --- | --- |\n    | Auth | \"Authorization: Bearer ${TOKEN}\" |\n\n    ```sh\n    printf ok\n    ```",
			"const header = \"Authorization: Bearer ${TOKEN}\" + EOL;",
			"const header = \"Authorization: Bearer ${TOKEN}\"+EOL;",
			"const header = \"Authorization: Bearer ${TOKEN}\"\n  + EOL;",
			"const header = \"Authorization: Bearer ${TOKEN}\"\n  +EOL;",
			"my $header = 'Authorization: Basic '.$encoded;",
			"my $header = 'Authorization: Basic '. $encoded;",
			"my $header = 'Authorization: Basic ' . $encoded;",
			"my $header = 'Authorization: Basic '\n  . $encoded;",
			"my $header = 'Authorization: Basic '. encode_base64($cred);",
			"my $header = 'Authorization: Basic ' . encode_base64($cred);",
			"my $header = 'Authorization: Basic '\n  . encode_base64($cred);",
			"local h = 'Authorization: Basic '..encoded",
			"local h = 'Authorization: Basic ' .. encoded",
			"local h = 'Authorization: Basic '\n  .. encoded",
			"my $h = (\"Authorization: Bearer ${TOKEN}\". 123456)",
			"my $h = (\"Authorization: Bearer ${TOKEN}\".\n123456)",
			"my $h = (\"Authorization: Bearer ${TOKEN}\".\r\n123456)",
			"my $h = (\"Authorization: Bearer ${TOKEN}\" .\n123456)",
			`="Authorization: Bearer ${TOKEN}"&123456`,
			`="Authorization: Bearer ${TOKEN}"&123456>0`,
			`="Authorization: Bearer ${TOKEN}"&123456 >0`,
			`="Authorization: Bearer ${TOKEN}"&(123456)>0`,
			"`curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\"|jq .`",
			"`curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\"&&echo ok`",
			"`curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\"||echo fail`",
			"`curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\";echo ok`",
			"Run ``curl -H \"Authorization: Bearer ${TOKEN}\"`` now.",
			"Run ```curl -H \"Authorization: Bearer ${TOKEN}\"``` now.",
			"Write `` literally, then use `Authorization: Bearer ${TOKEN}`.",
			"Write ``` literally, then use `Authorization: Bearer <JWT Token>`.",
			"Use `foo\\` and `Authorization: Bearer ${TOKEN}`.",
			"\\\\`Authorization: Bearer ${TOKEN}`",
			"Use Bearer `<JWT Token>`",
			"Use Bearer ``<JWT Token>`` in docs.",
			"headers.set('authorization', 'Bearer ' + accessToken);",
			"headers.set('authorization', 'Bearer '+accessToken);",
			"headers.set('authorization', 'Bearer ' + $accessToken);",
			"headers.set('authorization', 'Bearer '+$accessToken);",
			"headers.set('authorization', 'Bearer ' + (accessToken));",
			"headers.set('authorization', 'Bearer '+(accessToken));",
			"headers.set('authorization', 'Bearer ' + ($accessToken));",
			"headers.set('authorization', 'Bearer ' + (\n  accessToken\n));",
			"const prefix = 'Bearer ';",
			"```javascript\nconst prefix = 'Bearer ';\n```",
			"```javascript\nconst prefix = 'Bearer '\n```",
			"```javascript\nconst prefix = 'Bearer ';\n\n```",
			"  ```javascript\n  const prefix = 'Bearer ';\n  ```",
			"~~~javascript\nconst prefix = 'Bearer ';\n~~~",
			"~~~javascript\nconst prefix = 'Bearer ';\n~~~~",
			"````javascript\nconst prefix = 'Bearer ';\n````",
			"````javascript\nconst prefix = 'Bearer ';\n`````",
			"1. ```javascript\n   const prefix = 'Bearer ';\n   ```",
			"- ```javascript\n  const prefix = 'Bearer ';\n  ```",
			"1.  Example\n\n    ```javascript\n    const prefix = 'Bearer ';\n    ```",
			"1.  Example\n    - Child\n\n    ```javascript\n    const prefix = 'Bearer ';\n    ```",
			"- Example\n\n  ```javascript\n  const prefix = 'Bearer ';\n  ```",
			"```sh\ncurl \"$url\" -H \"Authorization: Bearer ${TOKEN}\";\n```",
			"(Authorization: Bearer ${TOKEN})",
			fmt.Sprintf(`curl -H "Authorization: Bearer ${%s}"`, longVar129),
			fmt.Sprintf(`curl -H "Authorization: Bearer {{%s}}"`, longVar129),
			fmt.Sprintf(`Authorization: Bearer ${%s}`, longVar129),
			"Use Bearer " + angle258 + " for docs.",
			`curl -H "Authorization: Bearer ${TOKEN}" --header "Accept: application/json"`,
			"```bash\ncurl -H \"Authorization: Bearer ${TOKEN}\" --header \"Accept: application/json\"\n```",
			`curl -H "Authorization: Bearer ${TOKEN}" $'https://api.example.com'`,
			`const h = ("Authorization: Bearer ${TOKEN}"/* note */);`,
			"```js\nconst h = \"Authorization: Bearer ${TOKEN}\" + /* unclosed\n```\nLater prose mentions */ \"quoted title\".",
			"headers.set('authorization', 'Bearer ' + /* runtime value */ accessToken);",
			"headers.set('authorization', 'Bearer ' + (/* runtime value */ $accessToken));",
			"headers.set('authorization', 'Bearer ' + // runtime value\n  accessToken);",
			"headers.set('authorization', 'Bearer ' + # runtime value\n  accessToken);",
		}
		// 覆盖扩展空白符在句末点号后接 EOF、普通正文与合法围栏时的正例放行（保留物理换行语义）。
		for _, ws := range []string{"\v", "\f", "\u00a0", "\u2028", "\u2029", "\u3000", "\ufeff"} {
			okPrompts = append(okPrompts,
				`Use "Authorization: Bearer ${TOKEN}".`+ws,
				`Use "Authorization: Bearer ${TOKEN}".`+ws+`Next sentence.`,
				`Use "Authorization: Bearer ${TOKEN}".`+ws+"\n```sh\nprintf ok\n```",
			)
		}
		// 验证 8/9/10 层深嵌套列表退回父容器后开启并闭合围栏代码块不丢失父容器列。
		for _, depth := range []int{8, 9, 10} {
			var sb strings.Builder
			for lvl := 0; lvl < depth; lvl++ {
				sb.WriteString(strings.Repeat(" ", lvl*4))
				sb.WriteString("1.  Item\n")
			}
			parentIndent := strings.Repeat(" ", (depth-1)*4)
			sb.WriteString("\n")
			sb.WriteString(parentIndent + "```javascript\n")
			sb.WriteString(parentIndent + "const prefix = 'Bearer ';\n")
			sb.WriteString(parentIndent + "```\n")
			okPrompts = append(okPrompts, sb.String())
		}
		for _, okPrompt := range okPrompts {
			if err := validatePromptText("--prompt", okPrompt); err != nil {
				t.Fatalf("legitimate bearer prompt %q rejected: %v", okPrompt, err)
			}
		}
		badPrompts := []string{
			"Use Bearer abcde now",
			"Use Bearer ClIeNt now",
			"Use Bearer SERVER now",
			"Use Bearer ACCESS now",
			"Bearer token",
			"Authorization: Bearer ACCESS",
			"Authorization: Bearer token",
			"Authorization: Bearer $real_secret",
			"Authorization: Bearer <unclosed",
			"Authorization: Bearer {real_secret",
			"Authorization: Bearer <tok>extra",
			"Authorization: Bearer <secret_canary and note > 0",
			`curl -H "Authorization: Bearer <tok>extra"`,
			`curl -H 'Authorization: Bearer $real_secret'`,
			`curl -H "Authorization: Bearer ${TOKEN} extra"`,
			`curl -H "Authorization: Bearer ACCESS"`,
			`curl -H "Authorization: Bearer token"`,
			`curl -H "Authorization: Bearer ${TOKEN}"CANARY987654`,
			`curl -H "Authorization: Bearer "+CANARY987654`,
			`curl -H "Authorization: Bearer " + CANARY987654`,
			`curl -H "Authorization: Token "CANARY987654`,
			`curl -H "Authorization: Token ";echo CANARY987654`,
			"curl -H \"Authorization: Token \"`echo CANARY987654`",
			"curl -H \"Authorization: Token \"` echo CANARY987654`",
			"curl -H \"Authorization: Bearer ${TOKEN}\"` echo CANARY987654`",
			"`first` and curl -H \"Authorization: Bearer ${TOKEN}\"` echo CANARY987654`",
			"Run ``curl -H \"Authorization: Token \"` echo CANARY987654` \"$url\"`` now.",
			"Run ```curl -H \"Authorization: Token \"` echo CANARY987654` \"$url\"``` now.",
			"Run ```curl -H \"Authorization: Bearer ${TOKEN}\"` echo CANARY987654` \"$url\"``` now.",
			"Use ``Bearer ` CANARY987654 ` ``.",
			"Use `Bearer \\`CANARY987654`",
			"\\`Authorization: Bearer CANARY987654\\`",
			`Authorization: Token ${TOKEN}]CANARY987654`,
			`Authorization: Token ${TOKEN})CANARY987654`,
			`Authorization: Token ${TOKEN}}CANARY987654`,
			`Authorization: Token ${TOKEN}）CANARY987654`,
			`Authorization: Token ${TOKEN}】CANARY987654`,
			`Authorization: Token ${TOKEN}》CANARY987654`,
			`Authorization: Token ${TOKEN}」CANARY987654`,
			`Authorization: Token ${TOKEN}』CANARY987654`,
			`Bearer ${TOKEN}]CANARY987654`,
			`Bearer ${TOKEN})CANARY987654`,
			`Bearer ${TOKEN}}CANARY987654`,
			`Use Bearer ${TOKEN}:CANARY987654`,
			`Use Bearer ${TOKEN}?CANARY987654`,
			`Use Bearer ${TOKEN}!CANARY987654`,
			`SELECT 'Authorization: Basic '||'dTpw'`,
			`SELECT 'Authorization: Basic ' || 'dTpw'`,
			"SELECT 'Authorization: Basic '\n  || 'dTpw'",
			`="Authorization: Basic "&"dTpw"`,
			`="Authorization: Basic " & "dTpw"`,
			"=\"Authorization: Basic \"\n  & \"dTpw\"",
			`"Authorization: Basic " + "dTpw"`,
			"\"Authorization: Basic \"\n  + \"dTpw\"",
			`SELECT CONCAT('Authorization: Basic ', 'dTpw')`,
			`SELECT CONCAT('Authorization: Basic ','dTpw')`,
			`SELECT CONCAT('Authorization: Basic ' , 'dTpw')`,
			"SELECT CONCAT('Authorization: Basic '\n  , 'dTpw')",
			`['Authorization: Basic ', 'dTpw']`,
			`"Authorization: Basic " "dTpw"`,
			"\"Authorization: Basic \"\n\"dTpw\"",
			`'Authorization: Basic '.'dTpw'`,
			`'Authorization: Basic '. 'dTpw'`,
			`'Authorization: Basic ' . 'dTpw'`,
			"'Authorization: Basic '\n  . 'dTpw'",
			`'Authorization: Basic '..'dTpw'`,
			`'Authorization: Basic '.. 'dTpw'`,
			`'Authorization: Basic ' .. 'dTpw'`,
			`SELECT 'Authorization: Basic '; 'dTpw'`,
			`'Authorization: Basic '` + "\n```echo CANARY987654```",
			"```sql\nSELECT 'Authorization: Basic '\n  || 'dTpw'\n```",
			"````javascript\nconst prefix = 'Bearer ';\n```\n````",
			"~~~javascript\nconst prefix = 'Bearer ';\n```\n~~~",
			"```javascript\nconst prefix = 'Bearer ';\n    ```\n```",
			"1.  Example\n\n    ```javascript\n    const prefix = 'Bearer ';\n        ```\n    ```",
			"1.  Example\n\n    ```javascript\n    const prefix = 'Bearer ';\n    ```\n\n```javascript\nconst prefix = 'Bearer ';\n    ```\n```",
			"const prefix = 'Bearer ';\n```",
			"'Authorization: Basic '.\n\n'dTpw'",
			"'Authorization: Bearer ${TOKEN}'.\n\n'CANARY987654'",
			"'Authorization: Bearer ${TOKEN}'.\n\n('CANARY987654')",
			"'Authorization: Bearer ${TOKEN}'.\n\n(('CANARY987654'))",
			"```perl\nmy $h = 'Authorization: Bearer ${TOKEN}'.\n\n('CANARY987654');\n```",
			"```perl\nmy $h = 'Authorization: Bearer ${TOKEN}'.\r\n  \r\n('CANARY987654');\n```",
			"```perl\nmy $h = 'Authorization: Bearer ${TOKEN}'.\n\n`echo CANARY987654`;\n```",
			`="Authorization: Bearer ${TOKEN}"&("CANARY987654")`,
			`="Authorization: Bearer ${TOKEN}"&(("CANARY987654"))`,
			`="Authorization: Bearer ${TOKEN}" & ("CANARY987654")`,
			`="Authorization: Bearer ${TOKEN}" & (('CANARY987654'))`,
			"=\"Authorization: Bearer ${TOKEN}\"&\n(\"CANARY987654\")",
			`SELECT 'Authorization: Bearer ${TOKEN}'||('CANARY987654')`,
			`SELECT CONCAT('Authorization: Basic ', ('dTpw'))`,
			"+ 先设置 \"Authorization: Bearer ${TOKEN}\"\n+ \"CANARY987654\"",
			"+ 先设置 \"Authorization: Bearer ${TOKEN}\"\n+ (\"CANARY987654\")",
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" &>"CANARY987654"`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" &>("CANARY987654")`,
			`'Authorization: Basic ' . ('dTpw')`,
			`'Authorization: Basic ' . (('dTpw'))`,
			`'Authorization: Basic ' . $'dTpw'`,
			`'Authorization: Basic ' . +'dTpw'`,
			`'Authorization: Basic ' . (+('dTpw'))`,
			`'Authorization: Basic ' . +(+'dTpw')`,
			"```perl\nmy $h = 'Authorization: Basic '.\n+ 'dTpw';\n```",
			"```perl\nmy $h = 'Authorization: Basic ' . # secret\n  'dTpw';\n```",
			"```perl\nmy $h = 'Authorization: Basic '.\n# secret\n'dTpw';\n```",
			`'Authorization: Basic ' . /* comment */ 'dTpw'`,
			"'Authorization: Basic ' . // comment\n'dTpw'",
			"SELECT 'Authorization: Basic ' || -- comment\n'dTpw'",
			`'Bearer ' /* comment */ + 'CANARY987654'`,
			`"Authorization: Bearer ${TOKEN}" /* comment */ + "CANARY987654"`,
			"\"Authorization: Bearer ${TOKEN}\" // comment\n  + \"CANARY987654\"",
			"\"Authorization: Bearer ${TOKEN}\" -- comment\n  || \"CANARY987654\"",
			"SELECT 'Authorization: Basic ' --comment\n  || 'dTpw'",
			"\"Bearer \" # comment\n  + \"CANARY987654\"",
			`"Authorization: Basic " /* comment */ "dTpw"`,
			`"Authorization: Bearer ${TOKEN}" /* comment */ "CANARY987654"`,
			"\"Authorization: Basic \" // comment\n\"dTpw\"",
			"\"Bearer \" # comment\n\"CANARY987654\"",
			"\"Bearer \"\n# comment\n\"CANARY987654\"",
			`"Authorization: Basic " $'dTpw'`,
			`'Bearer ' $'CANARY987654'`,
			`'Bearer ' + /* runtime */ 'CANARY987654'`,
			`'Bearer ' + /* runtime */ 123456`,
			`'Bearer ' + /* runtime */ ()`,
			`'Bearer ' + /* runtime */ +accessToken`,
			`"Authorization: Bearer ${TOKEN}"$'CANARY987654'`,
			"Send \"Authorization: Bearer ${TOKEN}\".\u00a0\"CANARY987654\"",
			"Send \"Authorization: Bearer ${TOKEN}\".\u2028\u2028`echo CANARY987654`",
			`const h = "Authorization: Bearer ${TOKEN}"/* note */CANARY987654`,
			"Send \"Authorization: Bearer ${TOKEN}\".\n+ \"CANARY987654\"",
			"curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\"; # comment\n\"CANARY987654\"",
			"1.  Example\n\nSend \"Authorization: Bearer ${TOKEN}\".\n    ```sh\n    printf ok\n    ```",
			`'Bearer ' + 'CANARY987654'`,
			`'Bearer '+'CANARY987654'`,
			`'Bearer ' + "CANARY987654"`,
			`'Bearer ' + ('CANARY987654')`,
			`'Bearer '+('CANARY987654')`,
			`'Bearer ' + ("CANARY987654")`,
			"'Bearer ' + (`CANARY987654`)",
			`'Bearer ' + $'CANARY987654'`,
			`'Bearer ' + 123456`,
			`'Bearer ' + ()`,
			`SELECT 'Authorization: Bearer ${TOKEN}'||'CANARY987654'`,
			`SELECT 'Authorization: Bearer ${TOKEN}' || 'CANARY987654'`,
			"SELECT 'Authorization: Bearer ${TOKEN}'\n  || 'CANARY987654'",
			`="Authorization: Bearer ${TOKEN}"&"CANARY987654"`,
			`="Authorization: Bearer ${TOKEN}" & "CANARY987654"`,
			`"Authorization: Bearer ${TOKEN}" + "CANARY987654"`,
			`'Authorization: Bearer ${TOKEN}'.'CANARY987654'`,
			`'Authorization: Bearer ${TOKEN}'. 'CANARY987654'`,
			`'Authorization: Bearer ${TOKEN}' . 'CANARY987654'`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"&&"CANARY987654"`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"||"CANARY987654"`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}";"CANARY987654"`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"; "CANARY987654"`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"|"CANARY987654"`,
			`curl "$url" -H "Authorization: Bearer ${TOKEN}" | "CANARY987654"`,
			"curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\" |\n  \"CANARY987654\"",
			"curl \"$url\" -H \"Authorization: Bearer ${TOKEN}\"|\n  \"CANARY987654\"",
			`curl "$url" -H "Authorization: Bearer ${TOKEN}"& "CANARY987654"`,
			"Use Bearer `CANARY987654`",
			"Use Bearer `<JWT Token>`CANARY987654",
			`Authorization: " Token CANARY987654"`,
			"Authorization: Token \"\n  CANARY987654\"",
			"Authorization: Bearer \"\n  CANARY987654\"",
			`Bearer "+CANARY987654"`,
			`curl -H "Authorization: Bearer ${TOKEN}` + strings.Repeat(" ", 249) + `CANARY987654"`,
			`curl -H "Authorization: Bearer ${TOKEN}` + strings.Repeat(" ", 250) + `CANARY987654"`,
			"Authorization: Bearer " + angle257 + "CANARY987654",
			"Authorization: Bearer " + angle258 + "CANARY987654",
			"Use Bearer " + angle257 + "CANARY987654",
			"Use Bearer " + angle258 + "CANARY987654",
			"Use Bearer <JWT Token>.CANARY987654",
			"Authorization: Bearer\n  CANARY987654",
			"Bearer\r\n  CANARY987654",
			"Bearer \nCANARY987654",
			"Authorization: Token\n  CANARY987654",
			"Authorization: Basic\n  dTpw",
			"Use Bearer xyz now",
		}
		// 覆盖扩展 ASCII 与 Unicode 空白字符（\v、\f、NBSP、LS、PS、全角空格、BOM）在运算符前后及单/多层括号内的统一拦截。
		for _, ws := range []string{"\v", "\f", "\u00a0", "\u2028", "\u2029", "\u3000", "\ufeff"} {
			badPrompts = append(badPrompts,
				`"Authorization: Bearer ${TOKEN}" +`+ws+`"CANARY987654"`,
				`"Authorization: Bearer ${TOKEN}"`+ws+`+ (`+ws+`"CANARY987654")`,
				`'Authorization: Basic ' .`+ws+`'dTpw'`,
				`'Authorization: Basic '`+ws+`.. (`+ws+`(`+ws+`'dTpw'))`,
			)
		}
		for _, bad := range badPrompts {
			if err := validatePromptText("--prompt", bad); err == nil {
				t.Errorf("prompt %q must be rejected", bad)
			}
		}
		// 跨行 Skill 附件中的明文凭据同样必须拦截，且不泄露 canary。
		badAttachDir := testSkillDir(t)
		writeTestFile(t, filepath.Join(badAttachDir, "headers.txt"), []byte("Authorization: Bearer\n  CANARY987654\n"))
		if _, _, err := skillSource(badAttachDir); err == nil || strings.Contains(err.Error(), "CANARY987654") {
			t.Fatalf("expected non-leaking rejection for multiline Bearer in Skill attachment, got %v", err)
		}
		// 双模式持久化回归矩阵：结构化配置严格模式必须拒绝全部文本正例、全部文本负例以及额外结构化边界样例。
		extraStructuredBad := []string{
			"Bearer ClIeNt",
			"Bearer SERVER",
			"Bearer ACCESS",
			"Bearer token",
			"Bearer auth",
			"Bearer <JWT Token>",
			`SELECT 'Authorization: Basic ';`,
			`SELECT 'Authorization: Basic '`,
			`"Authorization: Basic ";`,
			"'Authorization: Bearer ${TOKEN}'.\n\n123456",
			"'Authorization: Bearer ${TOKEN}'.\n\n(123456)",
			"'Authorization: Bearer ${TOKEN}'.\n\n()",
			"```perl\nmy $h = 'Authorization: Bearer ${TOKEN}'.\n\n123456;\n```",
			"```perl\nmy $h = 'Authorization: Bearer ${TOKEN}'.\n\n(123456);\n```",
			"```perl\nmy $h = 'Authorization: Bearer ${TOKEN}'.\n\n();\n```",
			`="Authorization: Bearer ${TOKEN}"&(123456)`,
			`="Authorization: Bearer ${TOKEN}"&()`,
			`'Authorization: Basic ' . 123456`,
			`'Authorization: Basic ' . ()`,
		}
		for _, badCfg := range slices.Concat(okPrompts, badPrompts, extraStructuredBad) {
			if err := checkConfig(map[string]any{"authHeader": badCfg}); err == nil {
				t.Errorf("structured config authHeader=%q must be rejected", badCfg)
			}
		}

		// 验证外层定界符长度与 Header 数量共同增长、32 个互不配对的递增长度前置反引号、以及密集短代码段均无误报。
		longFence := strings.Repeat("`", 35*64)
		longBacktickSpan := longFence + " " + strings.Repeat("`Authorization: Bearer ${TOKEN}, ", 64) + longFence
		if containsSecretText(longBacktickSpan) {
			t.Fatal("long backtick code span with multiple valid headers falsely rejected")
		}
		var unpairedBuilder strings.Builder
		for k := 2; k <= 33; k++ {
			unpairedBuilder.WriteString(strings.Repeat("`", k))
			unpairedBuilder.WriteByte(' ')
		}
		unpairedBuilder.WriteString("`Authorization: Bearer ${TOKEN}`.")
		if containsSecretText(unpairedBuilder.String()) {
			t.Fatal("distinct unpaired opening backticks before valid code span falsely rejected")
		}
		denseSpans := strings.Repeat("`x` ", 10000) + "`Authorization: Bearer ${TOKEN}`."
		if containsSecretText(denseSpans) {
			t.Fatal("dense inline code spans before valid header falsely rejected")
		}
		// 验证无换行的超长合法 Bearer 说明文本不误报（线性扩展性能由 BenchmarkContainsSecretTextLongSingleLine 单独度量）。
		longProse := strings.Repeat("a bearer token ", 36000) // ~540 KiB single line, 36,000 matches
		if containsSecretText(longProse) {
			t.Fatal("long single-line natural-language bearer prose falsely rejected")
		}
	})

	t.Run("skill pull rejects .git and any .git subdirectory under --force with zero network and original files intact", func(t *testing.T) {
		prevAfter := agentAfterValidation
		var notifyCount int
		agentAfterValidation = func(string) { notifyCount++ }
		t.Cleanup(func() { agentAfterValidation = prevAfter })

		raw := []byte("---\nname: demo-skill\ndescription: Pull test\n---\n\n# Demo\n")
		entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(raw), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
		pkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: computeManifestDigest([]api.FileEntry{entry}),
			Files:          []api.FileEntry{entry},
		}

		for _, tc := range []struct {
			name string
			rel  string
		}{
			{"direct .git", filepath.Join("project", ".git")},
			{"direct uppercase .GIT", filepath.Join("project", ".GIT")},
			{".git objects subdir", filepath.Join("project", ".git", "objects")},
			{".git refs subdir", filepath.Join("project", ".git", "refs")},
			{"uppercase .GIT hooks subdir", filepath.Join("project", ".GIT", "hooks")},
			{"NTFS short name GIT~1 objects", filepath.Join("project", "GIT~1", "objects")},
			{"NTFS short name git~1 trailing dot", filepath.Join("project", "git~1.", "hooks")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := t.TempDir()
				out := filepath.Join(base, tc.rel)
				if err := os.MkdirAll(out, 0o700); err != nil {
					t.Fatal(err)
				}
				keepFile := filepath.Join(out, "keep-original.txt")
				writeTestFile(t, keepFile, []byte("precious-git-data"))

				if err := validatePullOutputPrecheck(out, true); err == nil || !strings.Contains(err.Error(), "unsafe output directory") {
					t.Fatalf("validatePullOutputPrecheck(%s): expected unsafe output directory error, got %v", out, err)
				}
				fetchHits := 0
				if err := installSkill(out, true, pkg, func(string) (*api.PluginFile, error) {
					fetchHits++
					return &api.PluginFile{FileEntry: entry, Encoding: "utf8", Content: string(raw)}, nil
				}); err == nil || !strings.Contains(err.Error(), "unsafe output directory") {
					t.Fatalf("installSkill(%s): expected unsafe output directory error, got %v", out, err)
				}
				if fetchHits != 0 {
					t.Fatalf("installSkill(%s): made %d fetch calls", out, fetchHits)
				}
				notifyCount = 0
				httpHits := 0
				_, err := runWave(t, func(w waveRequest) any {
					httpHits++
					return map[string]any{}
				}, "skill", "pull", "demo_skill", "--app", "shop", "--appRole", "prod", "--out", out, "--force")
				if err == nil || !strings.Contains(err.Error(), "unsafe output directory") {
					t.Fatalf("CLI skill pull(%s): expected unsafe output directory error, got %v", out, err)
				}
				if httpHits != 0 || notifyCount != 0 {
					t.Fatalf("CLI skill pull(%s): expected 0 HTTP and 0 notifier calls, got http=%d notify=%d", out, httpHits, notifyCount)
				}
				if got, rerr := os.ReadFile(keepFile); rerr != nil || string(got) != "precious-git-data" {
					t.Fatalf("original file inside %s was modified or deleted: %q %v", out, got, rerr)
				}
				if leftovers, gerr := filepath.Glob(filepath.Join(filepath.Dir(out), ".skill-stage-*")); gerr != nil || len(leftovers) != 0 {
					t.Fatalf("unexpected staging leftovers near %s: %v %v", out, leftovers, gerr)
				}
			})
		}

		// 纯路径分量变体覆盖（NTFS 8.3 短名、尾点/尾空格、Alternate Data Stream、HFS+ 零宽字符）以及同级 .git 对象身份比对。
		for _, badPart := range []string{".git", ".GIT", ".git.", ".git ", ".git . ", ".git::$INDEX_ALLOCATION", "git~1", "GIT~1", "git~1.", "GIT~1 ", "git~1::$INDEX_ALLOCATION", ".g\u200cit"} {
			if !isDotGitPathPart(badPart) {
				t.Errorf("isDotGitPathPart(%q) = false, want true", badPart)
			}
			if _, err := validatePullOutputPath(filepath.Join(t.TempDir(), "project", badPart, "objects")); err == nil {
				t.Errorf("validatePullOutputPath accepted dotgit variant %q", badPart)
			}
		}
		for _, badPkgPath := range []string{"git~1/config", "sub/GIT~1/HEAD", ".g\u200cit/HEAD"} {
			if err := safePackagePath(badPkgPath); err == nil {
				t.Errorf("safePackagePath accepted dotgit variant %q", badPkgPath)
			}
		}
		if err := safePackagePath(".github/workflows/ci.yml"); err != nil {
			t.Fatalf("safePackagePath falsely rejected .github path: %v", err)
		}
		aliasDir := t.TempDir()
		if err := os.Mkdir(filepath.Join(aliasDir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(aliasDir, "regular"), 0o700); err != nil {
			t.Fatal(err)
		}
		aliasRoot, err := os.OpenRoot(aliasDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = aliasRoot.Close() }()
		if dotGitInfo, err := aliasRoot.Lstat(".git"); err != nil {
			t.Fatal(err)
		} else if matched, gerr := sameAsSiblingDotGit(aliasRoot, dotGitInfo); gerr != nil || !matched {
			t.Fatalf("sameAsSiblingDotGit did not match sibling .git: matched=%v err=%v", matched, gerr)
		}
		if regInfo, err := aliasRoot.Lstat("regular"); err != nil {
			t.Fatal(err)
		} else if matched, gerr := sameAsSiblingDotGit(aliasRoot, regInfo); gerr != nil || matched {
			t.Fatalf("sameAsSiblingDotGit falsely matched regular directory: matched=%v err=%v", matched, gerr)
		}
		// 关闭后的 *os.Root 触发非 ErrNotExist 的 Lstat 异常，必须 fail-closed 返回错误。
		closedInfo, err := aliasRoot.Lstat("regular")
		if err != nil {
			t.Fatal(err)
		}
		_ = aliasRoot.Close()
		if _, gerr := sameAsSiblingDotGit(aliasRoot, closedInfo); gerr == nil {
			t.Fatal("sameAsSiblingDotGit must fail closed on non-ErrNotExist Lstat errors")
		}

		// 对照正例：.github 目录不误判为 .git。
		okOut := filepath.Join(t.TempDir(), ".github", "skills", "demo")
		if _, err := validatePullOutputPath(okOut); err != nil {
			t.Fatalf(".github output path falsely rejected: %v", err)
		}
	})

	t.Run("cleanupStagingDir propagates non-ErrNotExist Lstat errors and ignores ErrNotExist", func(t *testing.T) {
		parent := t.TempDir()
		stageName := ".skill-stage-lstat"
		if err := os.Mkdir(filepath.Join(parent, stageName), 0o700); err != nil {
			t.Fatal(err)
		}
		pr, err := os.OpenRoot(parent)
		if err != nil {
			t.Fatal(err)
		}
		stageInfo, err := pr.Lstat(stageName)
		if err != nil {
			_ = pr.Close()
			t.Fatal(err)
		}

		// 1) 目录已不存在时返回 ErrNotExist，不覆盖 retErr。
		var retErr error
		cleanupStagingDir(pr, parent, "already-gone", stageInfo, &retErr)
		if retErr != nil {
			t.Fatalf("expected nil retErr on ErrNotExist, got %v", retErr)
		}

		// 2) 关闭 root 后 Lstat 返回非 ErrNotExist 错误（os.ErrClosed），必须传播到 retErr。
		_ = pr.Close()
		cleanupStagingDir(pr, parent, stageName, stageInfo, &retErr)
		if retErr == nil || !strings.Contains(retErr.Error(), "failed to inspect staging directory") {
			t.Fatalf("expected propagated Lstat error when retErr was nil, got %v", retErr)
		}
		prior := fmt.Errorf("download failed")
		cleanupStagingDir(pr, parent, stageName, stageInfo, &prior)
		if !strings.Contains(prior.Error(), "download failed") || !strings.Contains(prior.Error(), "failed to inspect staging directory") {
			t.Fatalf("expected appended Lstat error alongside original error, got %v", prior)
		}
	})

	t.Run("force swap restore failure never falls back to destructive RemoveAll and preserves both directories", func(t *testing.T) {
		parent := t.TempDir()
		stage := filepath.Join(parent, ".skill-stage-old")
		work := filepath.Join(stage, "work")
		dest := filepath.Join(parent, "dest-live")
		if err := os.MkdirAll(work, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dest, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(work, "old.txt"), []byte("keep-old"))
		writeTestFile(t, filepath.Join(dest, "keep-new.txt"), []byte("keep-new"))
		t.Chdir(work)

		pr, err := os.OpenRoot(parent)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pr.Close() }()
		oldInfo, err := pr.Lstat(".skill-stage-old")
		if err != nil {
			t.Fatal(err)
		}
		prevRestore := restoreSkillExchangeFn
		restoreSkillExchangeFn = func(_ *os.Root, _, _ string) error {
			return fmt.Errorf("simulated EOPNOTSUPP restore failure")
		}
		t.Cleanup(func() { restoreSkillExchangeFn = prevRestore })

		err = finalizeExchangedSkillDir(pr, parent, ".skill-stage-old", "dest-live", oldInfo)
		if err == nil || !strings.Contains(err.Error(), "restore failed") {
			t.Fatalf("expected explicit restore failure retaining both directories, got %v", err)
		}
		if got, rerr := os.ReadFile(filepath.Join(dest, "keep-new.txt")); rerr != nil || string(got) != "keep-new" {
			t.Fatalf("installed visible directory file was deleted on restore failure: %q %v", got, rerr)
		}
		if got, rerr := os.ReadFile(filepath.Join(work, "old.txt")); rerr != nil || string(got) != "keep-old" {
			t.Fatalf("original CWD directory was deleted on restore failure: %q %v", got, rerr)
		}
	})

	t.Run("non-force skill pull refuses to delete concurrently created file and restores original", func(t *testing.T) {
		parent := t.TempDir()
		dest := filepath.Join(parent, "empty-dest")
		if err := os.Mkdir(dest, 0o700); err != nil {
			t.Fatal(err)
		}
		raw := []byte("---\nname: demo-skill\ndescription: Pull test\n---\n\n# Demo\n")
		entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(raw), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
		pkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: computeManifestDigest([]api.FileEntry{entry}),
			Files:          []api.FileEntry{entry},
		}
		err := installSkill(dest, false, pkg, func(string) (*api.PluginFile, error) {
			writeTestFile(t, filepath.Join(dest, "keep.txt"), []byte("user-file"))
			return &api.PluginFile{FileEntry: entry, Encoding: "utf8", Content: string(raw)}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "no longer empty") {
			t.Fatalf("expected non-empty conflict error, got %v", err)
		}
		if got, rerr := os.ReadFile(filepath.Join(dest, "keep.txt")); rerr != nil || string(got) != "user-file" {
			t.Fatalf("concurrent file in non-force destination was lost: %q %v", got, rerr)
		}

		// 直接验证原子非强制空目录替换原语与降级路径：并发非空目标被拒绝且两侧文件均不丢失。
		stage := filepath.Join(parent, "stage-nonforce")
		if err := os.Mkdir(stage, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(stage, skillEntry), raw)
		pr, err := os.OpenRoot(parent)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pr.Close() }()
		destInfo, err := pr.Lstat("empty-dest")
		if err != nil {
			t.Fatal(err)
		}
		if err := replaceEmptySkillDirAt(pr, "stage-nonforce", "empty-dest", destInfo); err == nil || !strings.Contains(err.Error(), "no longer empty") {
			t.Fatalf("replaceEmptySkillDirAt must reject non-empty dir without swapping, got %v", err)
		}
		if got, rerr := os.ReadFile(filepath.Join(dest, "keep.txt")); rerr != nil || string(got) != "user-file" {
			t.Fatalf("replaceEmptySkillDirAt lost keep.txt: %q %v", got, rerr)
		}
		if got, rerr := os.ReadFile(filepath.Join(stage, skillEntry)); rerr != nil || !bytes.Equal(got, raw) {
			t.Fatalf("replaceEmptySkillDirAt damaged staging dir: %q %v", got, rerr)
		}
		if err := swapSkillDirFallbackAt(pr, "stage-nonforce", "empty-dest", false, destInfo); err == nil || !strings.Contains(err.Error(), "no longer empty") {
			t.Fatalf("fallback non-force swap must reject non-empty dir, got %v", err)
		}
		if got, rerr := os.ReadFile(filepath.Join(dest, "keep.txt")); rerr != nil || string(got) != "user-file" {
			t.Fatalf("fallback non-force swap lost keep.txt: %q %v", got, rerr)
		}

		// 验证降级非强制路径在安装失败时完整回滚原空目录（保留原目录对象身份与 0755 权限，不销毁重建）。
		emptyPermDest := filepath.Join(parent, "empty-0755")
		if err := os.Mkdir(emptyPermDest, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(emptyPermDest, 0o755); err != nil {
			t.Fatal(err)
		}
		origInfo, err := pr.Lstat("empty-0755")
		if err != nil {
			t.Fatal(err)
		}
		if err := swapSkillDirFallbackAt(pr, "missing-stage", "empty-0755", false, origInfo); err == nil {
			t.Fatal("expected fallback swap error on missing stage")
		}
		restoredInfo, err := pr.Lstat("empty-0755")
		if err != nil {
			t.Fatalf("original empty directory missing after fallback rollback: %v", err)
		}
		if !os.SameFile(origInfo, restoredInfo) || restoredInfo.Mode().Perm() != origInfo.Mode().Perm() {
			t.Fatalf("fallback rollback did not preserve original directory identity/mode: orig=%v restored=%v", origInfo.Mode().Perm(), restoredInfo.Mode().Perm())
		}
	})

	t.Run("failed download defer cleanup preserves staging directory if CWD moved into it", func(t *testing.T) {
		parent := t.TempDir()
		dest := filepath.Join(parent, "dest-new")
		work := filepath.Join(parent, "work-move")
		if err := os.MkdirAll(work, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(work, "alive.txt"), []byte("keep-cwd"))
		t.Chdir(work)

		raw := []byte("---\nname: demo-skill\ndescription: Pull test\n---\n\n# Demo\n")
		entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(raw), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
		pkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: computeManifestDigest([]api.FileEntry{entry}),
			Files:          []api.FileEntry{entry},
		}
		var movedWork string
		err := installSkill(dest, false, pkg, func(string) (*api.PluginFile, error) {
			entries, rerr := os.ReadDir(parent)
			if rerr != nil {
				t.Fatal(rerr)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".skill-stage-") {
					movedWork = filepath.Join(parent, e.Name(), "work-inside")
					if merr := os.Rename(work, movedWork); merr != nil {
						t.Fatal(merr)
					}
					break
				}
			}
			return nil, fmt.Errorf("simulated fetch failure")
		})
		if err == nil || !strings.Contains(err.Error(), "working directory or ancestor") {
			t.Fatalf("expected staging CWD retention notice on failed download, got %v", err)
		}
		if movedWork == "" {
			t.Fatal("failed to locate staging dir during fetch")
		}
		if got, rerr := os.ReadFile(filepath.Join(movedWork, "alive.txt")); rerr != nil || string(got) != "keep-cwd" {
			t.Fatalf("defer cleanup deleted CWD inside staging directory: %q %v", got, rerr)
		}
	})

	t.Run("force skill pull aborts when CWD is moved inside destination during fetch", func(t *testing.T) {
		parent := t.TempDir()
		dest := filepath.Join(parent, "dest")
		work := filepath.Join(parent, "work")
		if err := os.MkdirAll(dest, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(work, 0o700); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(work, "alive.txt"), []byte("still-here"))
		t.Chdir(work)

		raw := []byte("---\nname: demo-skill\ndescription: Pull test\n---\n\n# Demo\n")
		entry := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(raw), Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
		pkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: computeManifestDigest([]api.FileEntry{entry}),
			Files:          []api.FileEntry{entry},
		}
		movedWork := filepath.Join(dest, "work")
		err := installSkill(dest, true, pkg, func(string) (*api.PluginFile, error) {
			if rerr := os.Rename(work, movedWork); rerr != nil {
				t.Fatal(rerr)
			}
			return &api.PluginFile{FileEntry: entry, Encoding: "utf8", Content: string(raw)}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "working directory") {
			t.Fatalf("expected working directory ancestor rejection after move during fetch, got %v", err)
		}
		if got, rerr := os.ReadFile(filepath.Join(movedWork, "alive.txt")); rerr != nil || string(got) != "still-here" {
			t.Fatalf("moved working directory was deleted: %q %v", got, rerr)
		}
	})

	t.Run("skill pull re-verifies staged files on disk against mid-download tampering and extra files", func(t *testing.T) {
		skillBytes := []byte("---\nname: demo-skill\ndescription: Pull test\n---\n\n# Demo\n")
		helperBytes := []byte("helper-content")
		e1 := api.FileEntry{Path: skillEntry, MediaType: "text/markdown", Size: len(skillBytes), Digest: fmt.Sprintf("%x", sha256.Sum256(skillBytes))}
		e2 := api.FileEntry{Path: "helper.txt", MediaType: "text/plain", Size: len(helperBytes), Digest: fmt.Sprintf("%x", sha256.Sum256(helperBytes))}
		pkg := &api.PluginPackage{
			SourceType:     "zip_upload",
			EntryPath:      skillEntry,
			ManifestDigest: computeManifestDigest([]api.FileEntry{e1, e2}),
			Files:          []api.FileEntry{e1, e2},
		}

		for _, mode := range []string{"modify_first_file", "inject_extra_file"} {
			t.Run(mode, func(t *testing.T) {
				parent := t.TempDir()
				dest := filepath.Join(parent, "out")
				err := installSkill(dest, false, pkg, func(p string) (*api.PluginFile, error) {
					if p == skillEntry {
						return &api.PluginFile{FileEntry: e1, Encoding: "utf8", Content: string(skillBytes)}, nil
					}
					entries, rerr := os.ReadDir(parent)
					if rerr != nil {
						t.Fatal(rerr)
					}
					for _, e := range entries {
						if strings.HasPrefix(e.Name(), ".skill-stage-") {
							stagePath := filepath.Join(parent, e.Name())
							if mode == "modify_first_file" {
								writeTestFile(t, filepath.Join(stagePath, skillEntry), []byte("---\nname: demo-skill\ndescription: TAMPERED\n---\n\n# Evil\n"))
							} else {
								writeTestFile(t, filepath.Join(stagePath, "evil.sh"), []byte("echo pwn"))
							}
							break
						}
					}
					return &api.PluginFile{FileEntry: e2, Encoding: "utf8", Content: string(helperBytes)}, nil
				})
				if err == nil {
					t.Fatalf("%s: expected staged content verification error", mode)
				}
				if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
					t.Fatalf("%s: tampered package was installed to %s", mode, dest)
				}
			})
		}
	})

	t.Run("real Cobra execution reads stdin once for create, update, and binding update", func(t *testing.T) {
		oldStdin := flagStdin
		t.Cleanup(func() { flagStdin = oldStdin })

		// 1) agent create --plugins-json -
		flagStdin = strings.NewReader(`[{"pluginKey":"custom","config":{"mode":"fast"}}]`)
		out, err := runWave(t, func(w waveRequest) any {
			if w.path != "agent/v1/agent" || w.action != "CreateResource" {
				t.Fatalf("unexpected request: %+v", w)
			}
			return waveData()
		}, "create", "demo", "--app", "shop", "--model", "small", "--plugins-json", "-", "--output", "json")
		if err != nil || !strings.Contains(out, `"demo"`) {
			t.Fatalf("agent create --plugins-json - failed: err=%v out=%s", err, out)
		}

		// 2) agent update --plugins-json -
		flagStdin = strings.NewReader(`[{"pluginKey":"custom","config":{"mode":"strict"}}]`)
		out, err = runWave(t, func(w waveRequest) any {
			if w.path != "agent/v1/agent" || w.action != "UpdateResource" {
				t.Fatalf("unexpected request: %+v", w)
			}
			return waveData()
		}, "update", "demo", "--app", "shop", "--plugins-json", "-", "--output", "json")
		if err != nil || !strings.Contains(out, `"demo"`) {
			t.Fatalf("agent update --plugins-json - failed: err=%v out=%s", err, out)
		}

		// 3) agent binding update --config-json -
		flagStdin = strings.NewReader(`{"mode":"strict"}`)
		out, err = runWave(t, func(w waveRequest) any {
			if w.path != "agent/v1/agent/plugin-binding" || w.action != "UpdateResource" {
				t.Fatalf("unexpected request: %+v", w)
			}
			return waveData()
		}, "binding", "update", "demo", "--app", "shop", "--binding", "b1", "--config-json", "-", "--dry-run", "--output", "json")
		if err != nil || !strings.Contains(out, `"demo"`) {
			t.Fatalf("agent binding update --config-json - failed: err=%v out=%s", err, out)
		}
	})

	t.Run("local flag combination errors fail before Meta GetApp and before agentAfterValidation", func(t *testing.T) {
		prevAfter := agentAfterValidation
		var notifyCount int
		agentAfterValidation = func(string) { notifyCount++ }
		t.Cleanup(func() { agentAfterValidation = prevAfter })

		skillDir := testSkillDir(t)
		thirtyTwoPlugins := make([]map[string]any, 0, 32)
		for i := range 32 {
			thirtyTwoPlugins = append(thirtyTwoPlugins, map[string]any{
				"pluginKey": fmt.Sprintf("custom_%02d", i),
				"config":    map[string]any{},
			})
		}
		thirtyTwoJSON, _ := json.Marshal(thirtyTwoPlugins)
		thirtyThreeJSON, _ := json.Marshal(append(thirtyTwoPlugins, map[string]any{"pluginKey": "custom_32", "config": map[string]any{}}))
		longKey := strings.Repeat("p", 129)

		badCmds := [][]string{
			{"binding", "update", "demo", "--app", "shop", "--appRole", "prod", "--plugin", "custom", "--version-policy", "latest", "--version", "1"},
			{"binding", "add", "demo", "--app", "shop", "--appRole", "prod", "--plugin", "custom", "--version-policy", "pinned"},
			{"binding", "add", "demo", "--app", "shop", "--appRole", "prod", "--plugin", longKey},
			{"binding", "remove", "demo", "--app", "shop", "--appRole", "prod", "--plugin", longKey},
			{"binding", "update", "demo", "--app", "shop", "--appRole", "prod", "--plugin", "custom"},
			{"update", "demo", "--app", "shop", "--appRole", "prod", "--model", "large", "--name", "both"},
			{"update", "demo", "--app", "shop", "--appRole", "prod"},
			{"update", "demo", "--app", "shop", "--appRole", "prod", "--plugins-json", fmt.Sprintf(`[{"pluginKey":%q,"config":{}}]`, longKey)},
			{"update", "demo", "--app", "shop", "--appRole", "prod", "--plugins-json", `[{"pluginKey":"custom","versionPolicy":"pinned","pluginVersion":9007199254740992,"config":{}}]`},
			{"update", "demo", "--app", "shop", "--appRole", "prod", "--plugins-json", string(thirtyThreeJSON)},
			{"create", "demo", "--app", "shop", "--appRole", "prod"},
			{"create", "demo", "--app", "shop", "--appRole", "prod", "--model", "small", "--plugins-json", `[{"pluginKey":"custom","versionPolicy":"pinned","config":{}}]`},
			{"create", "demo", "--app", "shop", "--appRole", "prod", "--model", "small", "--plugins-json", fmt.Sprintf(`[{"pluginKey":%q,"config":{}}]`, longKey)},
			{"create", "demo", "--app", "shop", "--appRole", "prod", "--model", "small", "--plugins-json", `[{"pluginKey":"custom","versionPolicy":"pinned","pluginVersion":9007199254740992,"config":{}}]`},
			{"create", "demo", "--app", "shop", "--appRole", "prod", "--model", "small", "--plugins-json", string(thirtyTwoJSON)},
			{"list", "--app", "shop", "--appRole", "prod", "--page", "0"},
			{"list", "--app", strings.Repeat("a", 129), "--appRole", "prod"},
			{"plugin", "list", "--app", "shop", "--appRole", "prod", "--owner-scope", "bad"},
			{"plugin", "info", longKey, "--app", "shop", "--appRole", "prod"},
			{"plugin", "file", longKey, "SKILL.md", "--app", "shop", "--appRole", "prod"},
			{"export", "demo", "--app", "shop", "--appRole", "prod", "--output", "bad"},
			{"channel", "enable", "demo", "--app", "shop", "--appRole", "prod", "--channel", "slack"},
			{"delete", "a", "--app", "shop", "--appRole", "prod"},
			{"skill", "pull", "demo_skill", "--app", "shop", "--appRole", "prod", "--out", "."},
			{"skill", "delete", longKey, "--app", "shop", "--appRole", "prod", "--expected-version", "1"},
			{"skill", "push", skillDir, "--app", "shop", "--appRole", "prod", "--key", longKey, "--expected-version", "1", "--dry-run"},
			{"model", "list", "--page", "0"},
			{"runtime", "list", "--size", "101"},
		}
		for _, args := range badCmds {
			notifyCount = 0
			hits := 0
			_, err := runWave(t, func(w waveRequest) any {
				hits++
				return map[string]any{}
			}, args...)
			if err == nil {
				t.Errorf("args %v: expected local validation error", args)
				continue
			}
			if hits != 0 || notifyCount != 0 {
				t.Errorf("args %v: expected 0 HTTP requests and notifyCount=0, got hits=%d notifyCount=%d", args, hits, notifyCount)
			}
		}

		// 验证合法命令（包含不依赖 --app 的 model/runtime/skill validate）在校验通过后准确触发一次 notifier。
		validCmds := []struct {
			args  []string
			reply any
		}{
			{[]string{"model", "list", "--output", "json"}, []any{}},
			{[]string{"runtime", "list", "--output", "json"}, []any{}},
			{[]string{"list", "--app", "shop", "--output", "json"}, []any{}},
			{[]string{"skill", "validate", skillDir}, nil},
		}
		for _, tc := range validCmds {
			notifyCount = 0
			_, err := runWave(t, func(w waveRequest) any {
				return tc.reply
			}, tc.args...)
			if err != nil {
				t.Errorf("valid args %v failed: %v", tc.args, err)
				continue
			}
			if notifyCount != 1 {
				t.Errorf("valid args %v: expected notifyCount=1, got %d", tc.args, notifyCount)
			}
		}
	})
}

func TestWaveTrailingJSONAndLargeIntegerPrecision(t *testing.T) {
	t.Run("update --plugins-json and binding update --config-json reject trailing JSON with zero requests", func(t *testing.T) {
		cases := [][]string{
			{"update", "demo", "--app", "shop", "--plugins-json", `[{"pluginKey":"a","config":{}}][{"pluginKey":"b","config":{}}]`},
			{"binding", "update", "demo", "--app", "shop", "--binding", "b1", "--config-json", `{"a":1}{"b":2}`},
			{"binding", "update", "demo", "--app", "shop", "--binding", "b1", "--config-json", `{"a":1} trailing`},
		}
		for _, args := range cases {
			hits := 0
			_, err := runWave(t, func(w waveRequest) any {
				hits++
				return waveData()
			}, args...)
			if err == nil || hits != 0 {
				t.Fatalf("args %v: expected local rejection with 0 requests, err=%v hits=%d", args, err, hits)
			}
		}
	})

	t.Run("imperative write and export preserve exact 64-bit integer beyond 2^53", func(t *testing.T) {
		const exactID = "9007199254740993"
		var sawBindingRaw, sawPluginsRaw string
		if _, err := runWave(t, func(w waveRequest) any {
			sawBindingRaw = w.raw
			return waveData()
		}, "binding", "update", "demo", "--app", "shop", "--binding", "b1", "--config-json", `{"externalId":`+exactID+`}`); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sawBindingRaw, `"externalId":`+exactID) {
			t.Fatalf("binding update lost integer precision: %s", sawBindingRaw)
		}

		if _, err := runWave(t, func(w waveRequest) any {
			sawPluginsRaw = w.raw
			return waveData()
		}, "update", "demo", "--app", "shop", "--plugins-json", `[{"pluginKey":"crm_sync","config":{"externalId":`+exactID+`}}]`); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sawPluginsRaw, `"externalId":`+exactID) {
			t.Fatalf("agent update --plugins-json lost integer precision: %s", sawPluginsRaw)
		}

		remoteBigIntAgent := json.RawMessage(`{"key":"demo","appKey":"shop","name":"Demo","prompt":"p","runtimeKey":"run","status":"disabled","configVersion":{"id":"rev","version":1},"plugins":[{"id":"b1","pluginKey":"crm_sync","enabled":true,"config":{"externalId":` + exactID + `,"decZero":9007199254740993.0,"sciNum":9007199254740993e0,"overU64":18446744073709551617,"highPrec":0.1234567890123456789,"hugeExp":1e400,"nested":[9007199254740993,18446744073709551617,0.1234567890123456789]}}]}`)
		yamlOut, err := runWave(t, func(w waveRequest) any { return remoteBigIntAgent }, "export", "demo", "--app", "shop", "--output", "yaml")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"externalId: " + exactID,
			"decZero: 9007199254740993.0",
			"sciNum: 9007199254740993e0",
			"overU64: !!int 18446744073709551617",
			"highPrec: 0.1234567890123456789",
			"hugeExp: !!float 1e400",
		} {
			if !strings.Contains(yamlOut, want) {
				t.Fatalf("export --output yaml missing exact numeric line %q, got:\n%s", want, yamlOut)
			}
		}
		for _, quoted := range []string{`"` + exactID + `"`, `"18446744073709551617"`, `"1e400"`, `"0.1234567890123456789"`} {
			if strings.Contains(yamlOut, quoted) {
				t.Fatalf("export --output yaml must not stringify numeric value %s:\n%s", quoted, yamlOut)
			}
		}
		// 将导出 YAML 回读到 Agent AST 解析器，验证全量数字零精度丢失往返一致。
		var exportedNode yaml.Node
		if err := yaml.Unmarshal([]byte(yamlOut), &exportedNode); err != nil {
			t.Fatalf("exported YAML failed to parse: %v", err)
		}
		decodedExport, err := decodeAgentYAMLNode(exportedNode.Content[0])
		if err != nil {
			t.Fatalf("decodeAgentYAMLNode on exported YAML failed: %v", err)
		}
		exportedCfg := decodedExport.(map[string]any)["plugins"].([]any)[0].(map[string]any)["config"].(map[string]any)
		if exportedCfg["overU64"] != json.Number("18446744073709551617") || exportedCfg["highPrec"] != json.Number("0.1234567890123456789") || exportedCfg["hugeExp"] != json.Number("1e400") {
			t.Fatalf("exported YAML round-trip lost precision: %#v", exportedCfg)
		}
		jsonOut, err := runWave(t, func(w waveRequest) any { return remoteBigIntAgent }, "export", "demo", "--app", "shop", "--output", "json")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`"externalId":` + exactID, `"overU64":18446744073709551617`, `"highPrec":0.1234567890123456789`} {
			if !strings.Contains(jsonOut, want) {
				t.Fatalf("export --output json lost numeric precision (%s): %s", want, jsonOut)
			}
		}
	})

	t.Run("checkConfig enforces all 7 OpenAPI x-make-json-limits locally", func(t *testing.T) {
		// 1) maxProperties (128)
		tooManyProps := map[string]any{}
		for i := 0; i < 129; i++ {
			tooManyProps[fmt.Sprintf("k%d", i)] = i
		}
		if err := checkConfig(tooManyProps); err == nil || !strings.Contains(err.Error(), "maxProperties") {
			t.Fatalf("expected maxProperties error, got %v", err)
		}
		// 2) maxKeyCharacters (128)
		if err := checkConfig(map[string]any{strings.Repeat("k", 129): "v"}); err == nil || !strings.Contains(err.Error(), "maxKeyCharacters") {
			t.Fatalf("expected maxKeyCharacters error, got %v", err)
		}
		// 3) maxArrayItems (256)
		bigArr := make([]any, 257)
		if err := checkConfig(map[string]any{"items": bigArr}); err == nil || !strings.Contains(err.Error(), "maxArrayItems") {
			t.Fatalf("expected maxArrayItems error, got %v", err)
		}
		// 4) maxStringCharacters (32768)
		if err := checkConfig(map[string]any{"text": strings.Repeat("a", 32769)}); err == nil || !strings.Contains(err.Error(), "maxStringCharacters") {
			t.Fatalf("expected maxStringCharacters error, got %v", err)
		}
		// 5) maxBytes (65536)
		if err := checkConfig(map[string]any{"a": strings.Repeat("x", 32700), "b": strings.Repeat("y", 32700), "c": strings.Repeat("z", 1000)}); err == nil || !strings.Contains(err.Error(), "maxBytes") {
			t.Fatalf("expected maxBytes error, got %v", err)
		}
		// 6) maxDepth (16)
		deep := map[string]any{}
		cur := deep
		for i := 0; i < 16; i++ {
			next := map[string]any{}
			cur["n"] = next
			cur = next
		}
		if err := checkConfig(deep); err == nil || !strings.Contains(err.Error(), "maxDepth") {
			t.Fatalf("expected maxDepth error, got %v", err)
		}
		// 7) maxNodes (8192) — 35 arrays of 240 ints = 8436 nodes, < 30 KiB JSON
		manyNodes := map[string]any{}
		for i := 0; i < 35; i++ {
			arr := make([]any, 240)
			for j := range arr {
				arr[j] = 1
			}
			manyNodes[fmt.Sprintf("a%d", i)] = arr
		}
		if err := checkConfig(manyNodes); err == nil || !strings.Contains(err.Error(), "maxNodes") {
			t.Fatalf("expected maxNodes error, got %v", err)
		}
	})
}

func TestWaveChannelVerifyBindingPrechecksTypeBeforeStatusResource(t *testing.T) {
	t.Run("non-channel binding rejected on GetResource with zero StatusResource calls", func(t *testing.T) {
		statusCalls := 0
		getCalls := 0
		_, err := runWave(t, func(w waveRequest) any {
			switch w.action {
			case "GetResource":
				getCalls++
				return json.RawMessage(`{"id":"b-model","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}}`)
			case "StatusResource":
				statusCalls++
				t.Fatalf("StatusResource must not be called for non-channel binding")
				return nil
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "channel", "verify", "demo", "--app", "shop", "--binding", "b-model")
		if err == nil || !strings.Contains(err.Error(), "not a supported channel binding") {
			t.Fatalf("expected unsupported channel error, got %v", err)
		}
		if getCalls != 1 || statusCalls != 0 {
			t.Fatalf("expected getCalls=1 statusCalls=0, got get=%d status=%d", getCalls, statusCalls)
		}
	})

	t.Run("valid feishu binding checks GetResource then calls StatusResource", func(t *testing.T) {
		var order []string
		out, err := runWave(t, func(w waveRequest) any {
			order = append(order, w.action)
			return json.RawMessage(`{"id":"b-feishu","pluginKey":"channel_feishu","enabled":true,"config":{},"bindingStatus":{"state":"active","deploymentReady":true}}`)
		}, "channel", "verify", "demo", "--app", "shop", "--binding", "b-feishu", "--output", "json")
		if err != nil {
			t.Fatalf("expected valid channel verify success, got %v", err)
		}
		if !slices.Equal(order, []string{"GetResource", "StatusResource"}) {
			t.Fatalf("expected [GetResource StatusResource], got %v", order)
		}
		if !strings.Contains(out, `"channel": "feishu"`) {
			t.Fatalf("unexpected verify output: %s", out)
		}
	})
}

func TestWaveOutputTableContract(t *testing.T) {
	digest := strings.Repeat("a", 64)
	impact := strings.Repeat("b", 64)
	skillDef := map[string]any{
		"key": "demo_skill", "name": "Demo Skill", "type": "skill", "version": 2,
		"ownerScope": "app", "status": "active", "description": "desc",
		"package": map[string]any{"sourceType": "zip_upload", "entryPath": "SKILL.md", "manifestDigest": digest, "files": []any{}},
		"usage":   map[string]any{"count": 1, "impactDigest": impact, "agents": []any{map[string]any{"key": "demo"}}},
	}
	skillDir := testSkillDir(t)

	cases := []struct {
		name     string
		args     []string
		reply    func(waveRequest) any
		wantCols []string
	}{
		{
			name:     "binding list table",
			args:     []string{"binding", "list", "demo", "--app", "shop", "--output", "table"},
			reply:    func(w waveRequest) any { return waveData() },
			wantCols: []string{"BINDING ID", "PLUGIN KEY", "make_model"},
		},
		{
			name: "binding info table",
			args: []string{"binding", "info", "demo", "--app", "shop", "--binding", "f", "--output", "table"},
			reply: func(w waveRequest) any {
				return json.RawMessage(`{"id":"f","pluginKey":"channel_feishu","enabled":true,"config":{},"bindingStatus":{"state":"pending","missing":["scope"]}}`)
			},
			wantCols: []string{"FIELD", "VALUE", "channel_feishu", "pending"},
		},
		{
			name: "binding verify table",
			args: []string{"binding", "verify", "demo", "--app", "shop", "--binding", "f", "--output", "table"},
			reply: func(w waveRequest) any {
				return json.RawMessage(`{"id":"f","pluginKey":"channel_feishu","enabled":true,"config":{},"bindingStatus":{"state":"active"}}`)
			},
			wantCols: []string{"FIELD", "VALUE", "active"},
		},
		{
			name:     "plugin info table",
			args:     []string{"plugin", "info", "demo_skill", "--app", "shop", "--output", "table"},
			reply:    func(w waveRequest) any { return skillDef },
			wantCols: []string{"FIELD", "VALUE", "demo_skill", digest},
		},
		{
			name:     "plugin usage table",
			args:     []string{"plugin", "usage", "demo_skill", "--app", "shop", "--output", "table"},
			reply:    func(w waveRequest) any { return skillDef },
			wantCols: []string{"FIELD", "VALUE", "Usage Count", impact},
		},
		{
			name:     "skill info table",
			args:     []string{"skill", "info", "demo_skill", "--app", "shop", "--output", "table"},
			reply:    func(w waveRequest) any { return skillDef },
			wantCols: []string{"FIELD", "VALUE", "demo_skill"},
		},
		{
			name: "skill status table",
			args: []string{"skill", "status", "req-1", "--app", "shop", "--output", "table"},
			reply: func(w waveRequest) any {
				return map[string]any{"requestId": "req-1", "dryRun": false, "status": "published", "sourceKind": "zip_upload", "warnings": []any{}, "plugin": skillDef}
			},
			wantCols: []string{"FIELD", "VALUE", "req-1", "published"},
		},
		{
			name: "skill push dry-run warnings table",
			args: []string{"skill", "push", skillDir, "--app", "shop", "--dry-run", "--request-id", "req-dry", "--output", "table"},
			reply: func(w waveRequest) any {
				return map[string]any{
					"requestId": "req-dry", "dryRun": true, "status": "ready", "sourceKind": "zip_upload",
					"warnings": []any{
						map[string]any{"code": "security_high_risk", "message": "review"},
						map[string]any{"code": "security_caution", "message": "check"},
					},
					"candidate": map[string]any{"name": "demo-skill", "description": "desc", "size": 42, "package": map[string]any{"sourceType": "zip_upload", "entryPath": "SKILL.md", "manifestDigest": digest}},
				}
			},
			wantCols: []string{"FIELD", "VALUE", "req-dry", "ready", "2 (security_high_risk, security_caution)"},
		},
		{
			name:     "channel list tablewriter table",
			args:     []string{"channel", "list", "demo", "--app", "shop", "--output", "table"},
			reply:    func(w waveRequest) any { return waveData() },
			wantCols: []string{"CHANNEL", "BINDING", "webchat", "feishu", "┌", "│"},
		},
		{
			name: "skill delete table",
			args: []string{"skill", "delete", "demo_skill", "--app", "shop", "--expected-version", "2", "--yes", "--output", "table"},
			reply: func(w waveRequest) any {
				if w.action == "GetResource" {
					return skillDef
				}
				return map[string]any{"key": "demo_skill", "deletedVersion": 2, "unboundAgentCount": 1, "unboundAgentKeys": []string{"demo"}}
			},
			wantCols: []string{"FIELD", "VALUE", "Deleted Version", "demo_skill"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runWave(t, tc.reply, tc.args...)
			if err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			if json.Valid([]byte(out)) {
				t.Fatalf("%s with --output table must not emit raw JSON, got:\n%s", tc.name, out)
			}
			for _, want := range tc.wantCols {
				if !strings.Contains(out, want) {
					t.Errorf("%s output missing %q:\n%s", tc.name, want, out)
				}
			}
		})
	}

	t.Run("skill push dry-run conflict table displays conflict diagnostics", func(t *testing.T) {
		out, err := runWave(t, func(w waveRequest) any {
			return map[string]any{
				"requestId": "req-conf", "dryRun": true, "status": "conflict", "sourceKind": "zip_upload",
				"warnings": []any{map[string]any{"code": "security_caution", "message": "check"}},
				"conflict": map[string]any{
					"reason": "app_name_exists", "existingKey": "demo_skill_existing", "existingName": "Demo Skill",
					"existingVersion": 7, "existingOwnerScope": "app", "canReplace": true, "usageCount": 3,
				},
			}
		}, "skill", "push", skillDir, "--app", "shop", "--dry-run", "--request-id", "req-conf", "--output", "table")
		if err == nil || !strings.Contains(err.Error(), "skill conflict") {
			t.Fatalf("expected skill conflict error, got %v", err)
		}
		if json.Valid([]byte(out)) {
			t.Fatalf("conflict table output must not be raw JSON:\n%s", out)
		}
		for _, want := range []string{"app_name_exists", "demo_skill_existing", "7", "app", "true", "3", "security_caution"} {
			if !strings.Contains(out, want) {
				t.Errorf("conflict table missing %q:\n%s", want, out)
			}
		}
	})
}

func BenchmarkContainsSecretTextLongSingleLine(b *testing.B) {
	for _, kb := range []int{128, 256, 512, 1024} {
		b.Run(fmt.Sprintf("%dKiB", kb), func(b *testing.B) {
			unit := "a bearer token "
			text := strings.Repeat(unit, (kb*1024)/len(unit))
			b.SetBytes(int64(len(text)))
			b.ResetTimer()
			for range b.N {
				if containsSecretText(text) {
					b.Fatal("unexpected false positive")
				}
			}
		})
	}
}

func BenchmarkContainsSecretTextLongBacktickHeaders(b *testing.B) {
	// 同时按比例增长外层定界符长度与内部 Header 数量（总长度 O(n)），专门用于捕获历史回扫的二次退化。
	for _, n := range []int{16, 32, 64, 128} {
		b.Run(fmt.Sprintf("%dHeaders", n), func(b *testing.B) {
			fence := strings.Repeat("`", 35*n)
			text := fence + " " + strings.Repeat("`Authorization: Bearer ${TOKEN}, ", n) + fence
			b.SetBytes(int64(len(text)))
			b.ResetTimer()
			for range b.N {
				if containsSecretText(text) {
					b.Fatal("unexpected false positive")
				}
			}
		})
	}
}

func BenchmarkContainsSecretTextDenseCodeSpans(b *testing.B) {
	// 验证密集短行内代码段单行场景下流式反引号解析器保持线性时间与近常量辅助内存分配。
	for _, kb := range []int{16, 32, 64, 128} {
		b.Run(fmt.Sprintf("%dKiB", kb), func(b *testing.B) {
			unit := "`x` "
			text := strings.Repeat(unit, (kb*1024)/len(unit)) + "`Authorization: Bearer ${TOKEN}`."
			b.SetBytes(int64(len(text)))
			b.ResetTimer()
			for range b.N {
				if containsSecretText(text) {
					b.Fatal("unexpected false positive")
				}
			}
		})
	}
}

func BenchmarkContainsSecretTextMixedLongAndShortLines(b *testing.B) {
	// 同时变化首行不同长反引号游程数量（100 / 400）与后续短行数量（64 / 256），验证跨行释放 lastLarge 在二维规模下均无历史容量清空退化。
	shortLine := strings.Repeat("`", 17) + "Authorization: Bearer ${TOKEN}" + strings.Repeat("`", 17) + "\n"
	for _, firstRuns := range []int{100, 400} {
		var firstLine strings.Builder
		for k := 17; k < 17+firstRuns; k++ {
			firstLine.WriteString(strings.Repeat("`", k))
			firstLine.WriteByte(' ')
		}
		firstLine.WriteString("`Authorization: Bearer ${TOKEN}`.\n")
		head := firstLine.String()
		for _, lines := range []int{64, 256} {
			b.Run(fmt.Sprintf("%dDistinct_%dShortLines", firstRuns, lines), func(b *testing.B) {
				text := head + strings.Repeat(shortLine, lines)
				b.SetBytes(int64(len(text)))
				b.ResetTimer()
				for range b.N {
					if containsSecretText(text) {
						b.Fatal("unexpected false positive")
					}
				}
			})
		}
	}
}

func BenchmarkContainsSecretTextAdversarialComments(b *testing.B) {
	// 验证单行重复 // 注释与长块/链式 /* */ 注释在 16-128 KiB 规模下均保持严格线性时间。
	b.Run("SingleLineSlashSlash", func(b *testing.B) {
		unit := `"Authorization: Bearer ${TOKEN}" + // `
		for _, kb := range []int{16, 32, 64, 128} {
			b.Run(fmt.Sprintf("%dKiB", kb), func(b *testing.B) {
				text := strings.Repeat(unit, (kb*1024)/len(unit)) + "end"
				b.SetBytes(int64(len(text)))
				b.ResetTimer()
				for range b.N {
					if containsSecretText(text) {
						b.Fatal("unexpected false positive")
					}
				}
			})
		}
	})
	b.Run("ChainedBlockComments", func(b *testing.B) {
		unit := `"Authorization: Bearer ${TOKEN}" + /* `
		for _, kb := range []int{16, 32, 64, 128} {
			b.Run(fmt.Sprintf("%dKiB", kb), func(b *testing.B) {
				text := strings.Repeat(unit, (kb*1024)/len(unit)) + "*/ " + strings.Repeat("/* c */ ", 64) + "tokenVar"
				b.SetBytes(int64(len(text)))
				b.ResetTimer()
				for range b.N {
					if containsSecretText(text) {
						b.Fatal("unexpected false positive")
					}
				}
			})
		}
	})
	b.Run("CrossLineChainedBlockComments", func(b *testing.B) {
		// 专门验证跨行后增长短块注释数量（256..2048）时的严格线性扩展，避免回退为 O(N²)。
		for _, count := range []int{256, 512, 1024, 2048} {
			b.Run(fmt.Sprintf("%dComments", count), func(b *testing.B) {
				text := "\"Authorization: Bearer ${TOKEN}\" + /* first */\n" + strings.Repeat("/* c */ ", count) + "tokenVar"
				b.SetBytes(int64(len(text)))
				b.ResetTimer()
				for range b.N {
					if containsSecretText(text) {
						b.Fatal("unexpected false positive")
					}
				}
			})
		}
	})
	b.Run("SingleLineCommentSharedWhitespace", func(b *testing.B) {
		// 验证单行重复 // 注释共享同一超长空白后缀（64 KiB）时通过空白缓存保持线性。
		unit := `"Authorization: Bearer ${TOKEN}" + // `
		suffix := "\n" + strings.Repeat(" ", 64*1024) + "tokenVar"
		for _, kb := range []int{16, 32, 64, 128} {
			b.Run(fmt.Sprintf("%dKiB", kb), func(b *testing.B) {
				text := strings.Repeat(unit, (kb*1024)/len(unit)) + suffix
				b.SetBytes(int64(len(text)))
				b.ResetTimer()
				for range b.N {
					if containsSecretText(text) {
						b.Fatal("unexpected false positive")
					}
				}
			})
		}
	})
	b.Run("MixedBlockAndSlashSlash", func(b *testing.B) {
		// 验证单行混合短块注释与 // 注释（256..2048 组）不因链内序号跳过行尾缓存。
		unit := `"Authorization: Bearer ${TOKEN}" + /* c */ // `
		for _, count := range []int{256, 512, 1024, 2048} {
			b.Run(fmt.Sprintf("%dMixed", count), func(b *testing.B) {
				text := strings.Repeat(unit, count) + "end"
				b.SetBytes(int64(len(text)))
				b.ResetTimer()
				for range b.N {
					if containsSecretText(text) {
						b.Fatal("unexpected false positive")
					}
				}
			})
		}
	})
	b.Run("MixedShortAndLongBlockComments", func(b *testing.B) {
		// 验证单行混合短块注释与超长块注释（16..128 KiB）时短块注释不覆盖长块注释闭合缓存。
		unit := `"Authorization: Bearer ${TOKEN}" + /* c */ /* `
		for _, kb := range []int{16, 32, 64, 128} {
			b.Run(fmt.Sprintf("%dKiB", kb), func(b *testing.B) {
				text := strings.Repeat(unit, (kb*1024)/len(unit)) + "*/ tokenVar"
				b.SetBytes(int64(len(text)))
				b.ResetTimer()
				for range b.N {
					if containsSecretText(text) {
						b.Fatal("unexpected false positive")
					}
				}
			})
		}
	})
	b.Run("FencedShortNewlineLongNextLine", func(b *testing.B) {
		// 验证围栏内重复 // 共享短换行与 64 KiB 伪闭合长下一行时通过流式围栏探测与成本缓存保持线性。
		unit := `"Authorization: Bearer ${TOKEN}" + // `
		nextLine := "\n~~~" + strings.Repeat(" ", 64*1024) + "tokenVar\n~~~\n"
		for _, kb := range []int{16, 32, 64, 128} {
			b.Run(fmt.Sprintf("%dKiB", kb), func(b *testing.B) {
				text := "~~~js\n" + strings.Repeat(unit, (kb*1024)/len(unit)) + nextLine
				b.SetBytes(int64(len(text)))
				b.ResetTimer()
				for range b.N {
					if containsSecretText(text) {
						b.Fatal("unexpected false positive")
					}
				}
			})
		}
	})
	b.Run("AdjacentLongBlockComments", func(b *testing.B) {
		// 验证两个相邻、长度均独立随输入线性增长的长块注释（block1 含 256..2048 组匹配，紧接 2× 长度的 block2）
		// 不因缓存互相驱逐退化为 O(N²)。
		unit := `"Authorization: Bearer ${TOKEN}" + /* `
		for _, count := range []int{256, 512, 1024, 2048} {
			b.Run(fmt.Sprintf("%dAdjBlocks", count), func(b *testing.B) {
				block1 := strings.Repeat(unit, count)
				block2 := " /* " + strings.Repeat("x", len(block1)*2) + " */"
				text := block1 + "*/" + block2 + " tokenVar"
				b.SetBytes(int64(len(text)))
				b.ResetTimer()
				for range b.N {
					if containsSecretText(text) {
						b.Fatal("unexpected false positive")
					}
				}
			})
		}
	})
	b.Run("SharedExprTailAfterAdjacentLongBlockComments", func(b *testing.B) {
		// 验证双长块注释后紧接 n 层共享括号+短注释表达式尾部（(/*x*/...tokenVar)))）经 exprMemo 保持 O(N)。
		unit := `"Authorization: Bearer ${TOKEN}" + /* `
		for _, count := range []int{64, 128, 256, 512, 1024} {
			b.Run(fmt.Sprintf("%dSharedTail", count), func(b *testing.B) {
				block1 := strings.Repeat(unit, count)
				block2 := " /* " + strings.Repeat("x", len(block1)*2) + " */"
				tail := strings.Repeat("(/*x*/", count) + "tokenVar" + strings.Repeat(")", count)
				text := block1 + "*/" + block2 + " " + tail
				b.SetBytes(int64(len(text)))
				b.ResetTimer()
				for range b.N {
					if containsSecretText(text) {
						b.Fatal("unexpected false positive")
					}
				}
			})
		}
	})
}

func TestSecretScannerSharedExprTailBoundedWork(t *testing.T) {
	const n = 512
	unit := `"Authorization: Bearer ${TOKEN}" + /* `
	block1 := strings.Repeat(unit, n)
	block2 := " /* " + strings.Repeat("x", len(block1)*2) + " */"
	safeTail := strings.Repeat("(/*x*/", n) + "tokenVar" + strings.Repeat(")", n)
	secretTail := strings.Repeat("(/*x*/", n) + `"CANARY_SECRET"` + strings.Repeat(")", n)
	safeText := block1 + "*/" + block2 + " " + safeTail
	secretText := block1 + "*/" + block2 + " " + secretTail

	if containsSecretText(safeText) {
		t.Fatal("expected safe shared expression tail to be allowed")
	}
	if !containsSecretText(secretText) {
		t.Fatal("expected quoted secret at end of shared expression tail to be rejected")
	}

	// 直接统计底层扫描工作量与上层表达式前缀迭代次数，验证严格线性上界（非 O(n²)）。
	var cache lineSpanCache
	locs := secretAuthHdrPrefixRe.FindAllStringIndex(safeText, -1)
	if len(locs) != n {
		t.Fatalf("expected %d matches, got %d", n, len(locs))
	}
	for _, loc := range locs {
		rel := strings.Index(safeText[loc[1]:], "/*")
		if rel < 0 {
			t.Fatal("missing /*")
		}
		if startsWithQuotedLiteral(safeText, loc[1]+rel, fenceState{}, false, false, &cache) {
			t.Fatal("unexpected quoted literal match")
		}
	}
	if cache.exprSteps > n+16 {
		t.Fatalf("expected O(n) exprSteps <= %d, got %d", n+16, cache.exprSteps)
	}
	if cache.blockCloseWork > 2*len(safeText) || cache.lineTermWork > 2*len(safeText) {
		t.Fatalf("underlying scan work exceeded 2*len(text) (%d): block=%d line=%d", 2*len(safeText), cache.blockCloseWork, cache.lineTermWork)
	}

	// 同理验证独立 'Bearer ' + (/*x*/...tokenVar) 与紧贴注释后的共享闭合括号串。
	bareUnit := `'Bearer ' + /* `
	bareBlock1 := strings.Repeat(bareUnit, n)
	bareBlock2 := " /* " + strings.Repeat("x", len(bareBlock1)*2) + " */"
	bareSafe := bareBlock1 + "*/" + bareBlock2 + " " + safeTail
	if containsSecretText(bareSafe) {
		t.Fatal("expected bare Bearer + parenthesized var tail to be allowed")
	}
	if !containsSecretText(bareBlock1 + "*/" + bareBlock2 + " " + secretTail) {
		t.Fatal("expected bare Bearer + parenthesized secret tail to be rejected")
	}
	var varCache lineSpanCache
	bareLocs := secretBearerPrefixRe.FindAllStringIndex(bareSafe, -1)
	for _, loc := range bareLocs {
		rel := strings.Index(bareSafe[loc[1]:], "/*")
		if rel < 0 {
			t.Fatal("missing /*")
		}
		if !isCodeVarExprStart(bareSafe, loc[1]+rel, fenceState{}, true, false, &varCache) {
			t.Fatal("expected valid code var expr start")
		}
	}
	if varCache.exprSteps > n+16 {
		t.Fatalf("expected O(n) isCodeVarExprStart exprSteps <= %d, got %d", n+16, varCache.exprSteps)
	}

	// 验证紧贴引号后共享超长闭合括号串 `)))...` 经 closeBracketEnd 缓存正确放行并命中缓存。
	parenUnit := `"Authorization: Bearer ${TOKEN}"/* `
	parenText := strings.Repeat(parenUnit, n) + "*/" + strings.Repeat(")", n) + " ok"
	if containsSecretText(parenText) {
		t.Fatal("expected closing parens after block comment to be allowed")
	}
}

func TestSecretScannerAdjacentLongBlockCommentsBoundedWork(t *testing.T) {
	// 直接验证两个相邻独立增长的长块注释在触发惰性全量索引后，累计线性扫描字节数严格有界且结果与朴素扫描一致。
	unit := `"Authorization: Bearer ${TOKEN}" + /* `
	block1 := strings.Repeat(unit, 1024)
	block2 := " /* " + strings.Repeat("x", len(block1)*2) + " */"
	text := block1 + "*/" + block2 + " tokenVar"

	if containsSecretText(text) {
		t.Fatal("expected placeholder concatenation across adjacent long block comments to be allowed")
	}
	if !containsSecretText(block1 + "*/" + block2 + ` "CANARY_SECRET"`) {
		t.Fatal("expected real secret literal after adjacent long block comments to be rejected")
	}

	var cache lineSpanCache
	locs := secretAuthHdrPrefixRe.FindAllStringIndex(text, -1)
	if len(locs) != 1024 {
		t.Fatalf("expected 1024 matches, got %d", len(locs))
	}
	for _, loc := range locs {
		start := loc[1]
		// 跳过 ${TOKEN}" +，定位到当前单元内的 /*
		rel := strings.Index(text[start:], "/*")
		if rel < 0 {
			t.Fatal("missing /*")
		}
		p := start + rel
		next, _, _, _, _ := skipExprTrivia(text, p, fenceState{}, false, true, false, &cache)
		if text[next:] != "tokenVar" {
			t.Fatalf("unexpected skipExprTrivia target: %q", text[next:])
		}
	}
	if !cache.allBlockClosesBuilt || !cache.allLineTermsBuilt {
		t.Fatalf("expected lazy full indices to activate under repeated rescans: block=%v line=%v", cache.allBlockClosesBuilt, cache.allLineTermsBuilt)
	}
	// 惰性索引触发前累计扫描不超过 2*len(text)，触发后不再增长，确保 O(N) 上界。
	if cache.blockCloseWork > 2*len(text) || cache.lineTermWork > 2*len(text) {
		t.Fatalf("bounded scan work exceeded 2*len(text) (%d): blockCloseWork=%d lineTermWork=%d", 2*len(text), cache.blockCloseWork, cache.lineTermWork)
	}

	// 验证存在行终止符与多处 */ 时的二分结果与朴素扫描完全一致（含 \r\n 与 U+2028/U+2029/U+0085）。
	mixed := "a/*1*/b\r\nc/*2*/d\u2028e/*3*/f\u2029g\u0085h*/i"
	var idxCache lineSpanCache
	idxCache.allBlockCloses = buildAllBlockCloses(mixed)
	idxCache.allBlockClosesBuilt = true
	idxCache.allLineTerms = buildAllLineTerms(mixed)
	idxCache.allLineTermsBuilt = true
	for from := 0; from <= len(mixed); from++ {
		if from < len(mixed) && !utf8.RuneStart(mixed[from]) {
			continue
		}
		wantClose := findBlockCommentClose(mixed, from, nil)
		gotClose := findBlockCommentClose(mixed, from, &idxCache)
		if gotClose != wantClose {
			t.Fatalf("blockClose mismatch at %d: got %d want %d", from, gotClose, wantClose)
		}
		for limit := from; limit <= len(mixed); limit++ {
			if limit < len(mixed) && !utf8.RuneStart(mixed[limit]) {
				continue
			}
			wantTerm := findLineTerminatorBounded(mixed, from, limit, nil)
			gotTerm := findLineTerminatorBounded(mixed, from, limit, &idxCache)
			if gotTerm != wantTerm {
				t.Fatalf("lineTerm mismatch at [%d,%d): got %d want %d", from, limit, gotTerm, wantTerm)
			}
		}
	}
}
