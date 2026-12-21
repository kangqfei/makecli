// OpenAPI 3.1: 用真实 X-Make-Target 选择 schema，禁止内网依赖和私有接口。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

type agentTransport func(*http.Request) (*http.Response, error)

func (f agentTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func testResponse(status int, body string) *http.Response {
	return &http.Response{Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

type openapiTarget struct {
	Request struct {
		Ref string `json:"$ref"`
	} `json:"request"`
	Response struct {
		Ref string `json:"$ref"`
	} `json:"response"`
	Audience string `json:"x-make-audience"`
}

type publicContract struct {
	Paths map[string]struct {
		Post struct {
			Targets map[string]openapiTarget `json:"x-make-targets"`
		} `json:"post"`
	} `json:"paths"`
	compiler *jsonschema.Compiler
}

func loadContract(t *testing.T, version string) *publicContract {
	t.Helper()
	raw, err := os.ReadFile("testdata/public." + version + ".openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	c := &publicContract{compiler: jsonschema.NewCompiler()}
	if err := json.Unmarshal(raw, c); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Paths["/agents"]; ok {
		t.Fatal("internal route in public fixture")
	}
	if err := c.compiler.AddResource("mem:///api.json", doc); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *publicContract) validate(t *testing.T, ref string, raw []byte) error {
	t.Helper()
	schema, err := c.compiler.Compile("mem:///api.json" + ref)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return schema.Validate(value)
}

const contractBinding = `{"id":"binding_1","pluginKey":"make_model","enabled":true,"config":{"modelKey":"demo"},"pluginVersion":1}`
const contractAgent = `{"key":"demo","name":"Demo","appKey":"shop","runtimeKey":"runtime","status":"enabled","prompt":"","meta":{"id":"agent_00000000000070008000000000000000","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"},"configVersion":{"id":"agent_config_version_00000000000070008000000000000000","version":1},"plugins":[` + contractBinding + `]}`
const contractPlugin = `{"key":"skill","type":"skill","name":"Demo","description":"","status":"available","configSchema":{},"version":1}`

func TestAgentPublicContracts(t *testing.T) {
	for _, version := range []string{"master", "wave1a"} {
		t.Run(version, func(t *testing.T) {
			contract := loadContract(t, version)
			digest := strings.Repeat("a", 64)
			c := New("https://example.invalid/api/make", "private-test-token", WithAppRole(RoleBeta), WithDryRun(true), WithHeaders(map[string]string{"x-dry-Run": "true", agentCapabilitiesHeader: "control-gate-v1"}))
			seen := map[string]bool{}
			c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
				path := strings.TrimPrefix(r.URL.Path, "/api/make/agent/v1")
				action := r.Header.Get("X-Make-Target")
				target, ok := contract.Paths[path].Post.Targets[action]
				if !ok || (target.Audience != "public" && (version != "master" || target.Audience != "")) {
					t.Fatalf("unknown public action %s %s", path, action)
				}
				seen[path+action] = true
				if r.URL.RawQuery != "" {
					t.Fatalf("%s %s: unexpected query %q", path, action, r.URL.RawQuery)
				}
				if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "Bearer private-test-token" || r.Header.Get("X-Dry-Run") != "" {
					t.Fatal("unexpected protocol headers")
				}
				wantCap := ""
				if path == "/plugin" || path == "/plugin/file" {
					wantCap = PluginPackageV1
				}
				if gotCap := r.Header.Get(agentCapabilitiesHeader); gotCap != wantCap {
					t.Fatalf("%s %s: %s = %q, want %q", path, action, agentCapabilitiesHeader, gotCap, wantCap)
				}
				for k := range r.Header {
					allowed := []string{"Content-Type", "Authorization", "X-Make-Target", "X-Make-Source", "X-Make-App-Key", "Traceparent", "X-Log-Id"}
					if wantCap != "" {
						allowed = append(allowed, agentCapabilitiesHeader)
					}
					found := false
					for _, a := range allowed {
						if strings.EqualFold(k, a) {
							found = true
							break
						}
					}
					if !found {
						t.Fatalf("%s %s: unexpected header %q", path, action, k)
					}
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if err := contract.validate(t, target.Request.Ref, raw); err != nil {
					t.Fatalf("%s %s: %v", path, raw, err)
				}
				data := contractAgent
				extra := ""
				switch {
				case action == "MakeService.ListResources":
					data = "[]"
					extra = `,"pagination":{"page":1,"size":20,"total":0}`
				case path == "/agent" && action == "MakeService.DeleteResource":
					data = "{}"
				case path == "/agent/plugin-binding" && (action == "MakeService.GetResource" || action == "MakeService.StatusResource"):
					data = contractBinding
				case path == "/plugin/file":
					data = `{"key":"skill","version":1,"path":"SKILL.md","size":1,"encoding":"utf8","content":"x","mediaType":"text/plain","digestSha256":"` + digest + `"}`
				case path == "/plugin" && action == "MakeService.GetResource":
					data = contractPlugin
				case path == "/plugin" && action == "MakeService.DeleteResource":
					data = `{"key":"skill","deletedVersion":1,"unboundAgentCount":0,"unboundAgentKeys":[]}`
				case path == "/plugin":
					data = `{"requestId":"req","dryRun":false,"sourceKind":"zip_upload","status":"published","warnings":[],"plugin":` + contractPlugin + `}`
				}
				body := `{"code":200,"msg":"ok","data":` + data + extra + "}"
				if err := contract.validate(t, target.Response.Ref, []byte(body)); err != nil {
					t.Fatalf("%s %s: %v", path, body, err)
				}
				resp := testResponse(200, body)
				resp.Header.Set(agentCapabilitiesHeader, "other, plugin-package-v1")
				return resp, nil
			})
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			yes := true
			model := CreateAgentPlugin{PluginKey: "make_model", Enabled: &yes, Config: map[string]any{"modelKey": "demo"}}
			a, err := c.CreateAgent(CreateAgentRequest{AppKey: "shop", Name: "Demo", Key: "demo", Plugins: []CreateAgentPlugin{model}})
			check(err)
			if a.Model() != "demo" || a.ConfigVersion.Version != 1 || a.Meta.ID == "" {
				t.Fatal("bad projection")
			}
			_, err = c.GetAgent("demo", "shop")
			check(err)
			_, _, err = c.ForApp("shop").ListAgents(1, 20, "appKey == 'shop'")
			check(err)
			_, err = c.SetAgentStatus("demo", "shop", "enabled")
			check(err)
			check(c.DeleteAgent("demo", "shop", ""))
			_, _, err = c.ListAgentModels(1, 20)
			check(err)
			_, _, err = c.ListAgentRuntimes(1, 20)
			check(err)
			_, _, err = c.ListAgentPlugins("shop", 1, 20, "", nil)
			check(err)
			_, err = c.GetPlugin("shop", "skill", 1)
			check(err)
			_, err = c.DeleteSkill("shop", "skill", "req", 1, digest)
			check(err)
			if version == "wave1a" {
				name, empty, status := "Demo", "", "enabled"
				plugins := []PluginBindingWrite{{CreateAgentPlugin: model, ID: "binding_1"}}
				_, err = c.UpdateAgent(UpdateAgentRequest{Key: "demo", AppKey: "shop", Name: &name, Description: &empty, Prompt: &empty, RuntimeKey: &name, Status: &status, Plugins: &plugins, ExpectedConfigVersionID: "rev", DryRun: true, RequestID: "req"})
				check(err)
				check(c.DeleteAgent("demo", "shop", "rev"))
				_, _, err = c.ListAgentPlugins("shop", 1, 20, "type == 'skill'", []string{"usage", "files"})
				check(err)
				_, err = c.GetPlugin("shop", "skill", 0, "usage", "files")
				check(err)
				_, err = c.GetPluginFile("shop", "skill", 1, "SKILL.md")
				check(err)
				target := BindingTarget{AppKey: "shop", AgentKey: "demo", BindingID: "binding_1"}
				for _, verify := range []bool{false, true} {
					_, err = c.ReadBinding(target, verify)
					check(err)
				}
				m := BindingMutation{BindingTarget: target, RequestID: "req", ExpectedConfigVersionID: "rev", DryRun: true}
				pinned := 1
				_, err = c.PatchBinding(BindingPatch{BindingMutation: m, Config: &model.Config, VersionPolicy: "pinned", PluginVersion: &pinned, Enabled: &yes})
				check(err)
				_, err = c.DeleteBinding(m)
				check(err)
				m.BindingID, m.PluginKey = "", "make_model"
				_, err = c.PatchBinding(BindingPatch{BindingMutation: m})
				check(err)
				_, err = c.DeleteBinding(m)
				check(err)
				write := PluginWrite{AppKey: "shop", RequestID: "req", DryRun: true, Source: PluginSource{Kind: "zip_upload", FileName: "x.zip", Archive: "eA=="}}
				result, err := c.WriteSkill(write)
				check(err)
				if !result.Accepts(PluginPackageV1) || result.Accepts("plugin") {
					t.Fatal("capability echo")
				}
				write.Source = PluginSource{Kind: "github", URL: "https://github.com/org/repo/tree/main/demo"}
				_, err = c.WriteSkill(write)
				check(err)
				write.Key, write.ExpectedVersion, write.DryRun = "skill", 1, false
				write.Source.ExpectedManifestDigest = digest
				_, err = c.WriteSkill(write)
				check(err)
				write.Source = PluginSource{Kind: "markdown_upload", FileName: "SKILL.md", Content: "demo", ExpectedManifestDigest: digest}
				_, err = c.WriteSkill(write)
				check(err)
				_, err = c.SkillStatus("shop", "req")
				check(err)
				for _, path := range []string{"/agent", "/agent/plugin-binding", "/plugin", "/plugin/file", "/model", "/runtime"} {
					for verb := range contract.Paths[path].Post.Targets {
						if !seen[path+verb] {
							t.Errorf("uncovered %s %s", path, verb)
						}
					}
				}
			}
			ref := contract.Paths["/agent"].Post.Targets["MakeService.CreateResource"].Request.Ref
			for _, bad := range []string{
				`{"key":"demo","name":"demo","appKey":"shop"}`,
				`{"key":"demo","name":"demo","appKey":"shop","plugins":{}}`,
				`{"key":"demo","name":"demo","appKey":"shop","plugins":[],"modelKey":"old"}`,
				`{"key":"demo","name":"demo","appKey":"shop","plugins":[{"pluginKey":"test","config":{},"id":"bad"}]}`,
			} {
				if contract.validate(t, ref, []byte(bad)) == nil {
					t.Errorf("accepted invalid input %s", bad)
				}
			}
			cfg := map[string]any{}
			for i := range 129 {
				cfg[fmt.Sprint(i)] = i
			}
			raw, _ := json.Marshal(CreateAgentRequest{Key: "demo", Name: "demo", AppKey: "shop", Plugins: []CreateAgentPlugin{{PluginKey: "test", Config: cfg}}})
			if contract.validate(t, ref, raw) == nil {
				t.Error("maxProperties ignored")
			}
		})
	}
}

func TestAgentSecurityBoundary(t *testing.T) {
	for _, format := range []DebugFormat{DebugText, DebugJSON} {
		var buf bytes.Buffer
		headers := map[string]string{}
		for _, k := range []string{"Proxy-Authorization", "Cookie", "Set-Cookie", "X-Console-User-Token", "X-Make-Principal", "X-Make-Principal-Signature"} {
			headers[k] = "secret-canary"
		}
		c := New("https://example.invalid", "secret-canary", WithHeaders(headers), WithDebug(true, format))
		c.debug.w = &buf
		c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
			resp := testResponse(200, `{"code":200,"data":{}}`)
			if strings.Contains(r.URL.Path, "/agent/v1/") {
				resp = testResponse(409, `{"code":409,"msg":"Bearer secret-canary","data":{"reason":"config_version_conflict","currentRevision":"rev2","requestId":"req","details":{"field":"name","secret":"hidden-value"}}}`)
			}
			for k, v := range headers {
				resp.Header.Set(k, v)
			}
			resp.Header.Set("Authorization", "Bearer secret-canary")
			return resp, nil
		})
		if err := c.CreateApp("demo", "Demo", nil); err != nil {
			t.Fatal(err)
		}
		_, err := c.CreateAgent(CreateAgentRequest{Prompt: "hidden-value", Plugins: []CreateAgentPlugin{{Config: map[string]any{"password": "hidden-value"}}}})
		var e *AgentError
		if !errors.As(err, &e) || e.HTTPStatus != 409 || e.Data.RequestID != "req" || e.Data.CurrentRevision != "rev2" || !strings.Contains(err.Error(), "config_version_conflict") {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(e)
		if !bytes.Contains(raw, []byte(`"field":"name"`)) {
			t.Fatal("safe details missing")
		}
		_, _ = c.WriteSkill(PluginWrite{Source: PluginSource{Archive: "hidden-value"}})
		out := buf.String() + string(raw) + err.Error()
		for _, s := range []string{"secret-canary", "Bearer ", "hidden-value"} {
			if strings.Contains(out, s) {
				t.Errorf("leak in format %d", format)
			}
		}
	}
	if _, err := readResponse(strings.NewReader(strings.Repeat("x", responseLimit+1))); err == nil {
		t.Error("oversize response accepted")
	}
}

func TestAgentErrorDiagnostics(t *testing.T) {
	for _, tc := range []struct{ msg, want string }{
		{"invalid field: prompt exceeds max length 32768", "invalid field: prompt exceeds max length 32768"},
		{"plugin config schema validation failed: missing modelKey", "plugin config schema validation failed: missing modelKey"},
		{"missing required secret field apiKey", "missing required secret field apiKey"},
		{"Bearer fake-value expired", "[REDACTED] expired"},
		{"invalid password=fake-value for user", "invalid [REDACTED] for user"},
		{`{"secret":"fake \"quoted\" value"}`, "{[REDACTED]}"},
		{"Authorization: Bearer fake-value", "[REDACTED]"},
		{"Cookie: sid=fake; second=fake", "[REDACTED]"},
		{`password="unfinished fake value`, "[REDACTED]"},
		{"accessToken = 'two words' missing scope", "[REDACTED] missing scope"},
		{"archiveBase64: dGVzdA==", "[REDACTED]"},
		{"JWT eyJ0eXAiOiJKV1QifQ.eyJrIjoxfQ.test-sig", "JWT [REDACTED]"},
		{"data " + strings.Repeat("YWJj", 32), "data [REDACTED]"},
		{"-----BEGIN RSA PRIVATE KEY-----\nprivate\n-----END RSA PRIVATE KEY----- invalid", "[REDACTED] invalid"},
		{"-----BEGIN PRIVATE KEY-----\ntruncated", "[REDACTED]"},
	} {
		raw, err := json.Marshal(map[string]any{"code": 400, "msg": tc.msg, "data": map[string]any{"reason": tc.msg, "details": map[string]string{"field": tc.msg}}})
		if err != nil {
			t.Fatal(err)
		}
		err = checkAgentResponse(400, raw, nil)
		var e *AgentError
		if !errors.As(err, &e) || e.Message != tc.want || e.Data.Reason != tc.want || e.Data.Details.(map[string]any)["field"] != tc.want {
			t.Errorf("want %q in all diagnostics, got %+v", tc.want, err)
		}
	}
}

func TestAgentCatalogStructuredErrors(t *testing.T) {
	for _, path := range []string{"model", "runtime"} {
		t.Run(path, func(t *testing.T) {
			c := New("https://example.invalid", "fake-token")
			c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/agent/v1/"+path {
					t.Fatal(r.URL)
				}
				// A business error has an object in data, not the successful list shape.
				return testResponse(200, `{"code":401,"msg":"expired password=hidden","data":{"reason":"expired","requestId":"req"}}`), nil
			})
			var err error
			if path == "model" {
				_, _, err = c.ListAgentModels(1, 20)
			} else {
				_, _, err = c.ListAgentRuntimes(1, 20)
			}
			var e *AgentError
			if !errors.As(err, &e) || !errors.Is(err, ErrAuthFailed) || e.HTTPStatus != 200 || e.Code != 401 ||
				e.Data.Reason != "expired" || e.Data.RequestID != "req" || e.Message != "expired [REDACTED]" {
				t.Fatalf("lost structured catalog error: %v", err)
			}
		})
	}
}

func TestAgentAppRoleIsolation(t *testing.T) {
	c := New("https://example.invalid", "test-token", WithAppRole(RoleBeta))
	var seen []string
	c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.RequestURI())
		return testResponse(200, `{"code":200,"data":{"key":"demo","appKey":"shop"}}`), nil
	})
	if _, err := c.GetAgent("demo", "shop"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetApp("shop"); err != nil {
		t.Fatal(err)
	}
	if err := c.post("x", "/code/v1/repository?version=1", nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(seen, " "); got != "/agent/v1/agent /meta/v1/app?appRole=beta /code/v1/repository?version=1&appRole=beta" {
		t.Fatal(got)
	}
}

func TestStrictErrorEnvelopeOptionalFieldsAndLengths(t *testing.T) {
	t.Run("accepts valid optional fields including integer currentRevision", func(t *testing.T) {
		raw := []byte(`{"code":404,"msg":"not found","data":{"reason":"not_found","requestId":"req-123","currentRevision":1,"details":{"field":"key"}}}`)
		err := checkAgentResponse(404, raw, nil)
		var e *AgentError
		if !errors.As(err, &e) {
			t.Fatalf("expected AgentError, got %T", err)
		}
		if !e.IsNotFound() || !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected strict not_found, got %+v", e)
		}
		if e.Data.RequestID != "req-123" || e.Data.CurrentRevision != "1" {
			t.Fatalf("expected decoded optional fields, got requestId=%q currentRevision=%q", e.Data.RequestID, e.Data.CurrentRevision)
		}
		det, ok := e.Data.Details.(map[string]any)
		if !ok || det["field"] != "key" {
			t.Fatalf("expected filtered details map, got %#v", e.Data.Details)
		}
	})

	t.Run("accepts details at exact x-make-json-limits boundaries", func(t *testing.T) {
		arr256 := "[" + strings.Repeat("0,", 255) + "0]"
		str32768 := strings.Repeat("s", 32768)
		deep16 := strings.Repeat(`{"a":`, 15) + `{"leaf":"ok"}` + strings.Repeat(`}`, 15)
		var obj128 strings.Builder
		obj128.WriteByte('{')
		for i := range 128 {
			if i > 0 {
				obj128.WriteByte(',')
			}
			fmt.Fprintf(&obj128, `"k%03d":1`, i)
		}
		obj128.WriteByte('}')
		nestedKey128 := `{"nested":{"` + strings.Repeat("k", 128) + `":1}}`
		// 精确 8192 个节点：1 根对象 + 31*(1 数组 + 256 元素) + 1*(1 数组 + 223 元素) = 1 + 7967 + 224 = 8192。
		var nodes8192 strings.Builder
		nodes8192.WriteByte('{')
		for i := range 31 {
			if i > 0 {
				nodes8192.WriteByte(',')
			}
			fmt.Fprintf(&nodes8192, `"a%02d":%s`, i, arr256)
		}
		nodes8192.WriteString(`,"last":[` + strings.Repeat("0,", 222) + `0]}`)

		for _, tc := range []struct {
			name    string
			details string
		}{
			{"exact 65536 bytes maxBytes", `{"a":"` + str32768 + `","b":"` + strings.Repeat("b", 32753) + `"}`},
			{"256 array items", `{"x":` + arr256 + `}`},
			{"32768 string chars", `{"x":"` + str32768 + `"}`},
			{"depth 16 nested objects", deep16},
			{"128 nested properties", `{"nested":` + obj128.String() + `}`},
			{"128-char nested key", nestedKey128},
			{"8192 total nodes", nodes8192.String()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":` + tc.details + `}}`)
				err := checkAgentResponse(404, raw, nil)
				var e *AgentError
				if !errors.As(err, &e) || !e.IsNotFound() {
					t.Fatalf("%s: expected valid boundary details to satisfy IsNotFound, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("rejects malformed optional fields, x-make-json-limits violations, duplicate keys and invalid UTF-8", func(t *testing.T) {
		arr257 := "[" + strings.Repeat("0,", 256) + "0]"
		deep17 := strings.Repeat(`{"a":`, 16) + `{}` + strings.Repeat(`}`, 16)
		deep18 := strings.Repeat(`{"a":`, 17) + `{}` + strings.Repeat(`}`, 17)
		var obj129 strings.Builder
		obj129.WriteByte('{')
		for i := range 129 {
			if i > 0 {
				obj129.WriteByte(',')
			}
			fmt.Fprintf(&obj129, `"k%03d":1`, i)
		}
		obj129.WriteByte('}')
		arr256 := "[" + strings.Repeat("0,", 255) + "0]"
		var nodes8193 strings.Builder
		nodes8193.WriteByte('{')
		for i := range 31 {
			if i > 0 {
				nodes8193.WriteByte(',')
			}
			fmt.Fprintf(&nodes8193, `"a%02d":%s`, i, arr256)
		}
		nodes8193.WriteString(`,"last":[` + strings.Repeat("0,", 223) + `0]}`)

		badCases := []struct {
			name string
			raw  []byte
		}{
			{"integer requestId", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","requestId":42}}`)},
			{"empty requestId", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","requestId":""}}`)},
			{"overlong requestId", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","requestId":"` + strings.Repeat("r", 129) + `"}}`)},
			{"negative currentRevision", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","currentRevision":-1}}`)},
			{"oversized integer currentRevision", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","currentRevision":9007199254740992}}`)},
			{"object currentRevision", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","currentRevision":{}}}`)},
			{"whitespace in string currentRevision", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","currentRevision":"rev 1"}}`)},
			{"empty string currentRevision", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","currentRevision":""}}`)},
			{"array details", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":[]}}`)},
			{"null details", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":null}}`)},
			{"msg exceeding 4096 chars", []byte(`{"code":404,"msg":"` + strings.Repeat("m", 4097) + `","data":{"reason":"not_found"}}`)},
			{"reason exceeding 128 chars", []byte(`{"code":404,"msg":"missing","data":{"reason":"` + strings.Repeat("e", 129) + `"}}`)},
			{"details 65537 bytes exceeds maxBytes", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"a":"` + strings.Repeat("a", 32768) + `","b":"` + strings.Repeat("b", 32754) + `"}}}`)},
			{"details 257 array items", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"x":` + arr257 + `}}}`)},
			{"details 32769 string chars", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"x":"` + strings.Repeat("s", 32769) + `"}}}`)},
			{"details 129-char nested key", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"nested":{"` + strings.Repeat("k", 129) + `":1}}}}`)},
			{"details nesting depth 17", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":` + deep17 + `}}`)},
			{"details nesting depth 18", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":` + deep18 + `}}`)},
			{"details nested object 129 properties", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"nested":` + obj129.String() + `}}}`)},
			{"details 8193 total nodes", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":` + nodes8193.String() + `}}`)},
			{"details top-level duplicate key", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"a":1,"a":2}}}`)},
			{"details nested duplicate key", []byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"x":{"k":1,"k":2}}}}`)},
			{"invalid UTF-8 in msg", append(append([]byte(`{"code":404,"msg":"bad`), 0xff), []byte(`","data":{"reason":"not_found"}}`)...)},
			{"invalid UTF-8 in details", append(append([]byte(`{"code":404,"msg":"missing","data":{"reason":"not_found","details":{"x":"`), 0xff), []byte(`"}}}`)...)},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				err := checkAgentResponse(404, tc.raw, nil)
				var e *AgentError
				if !errors.As(err, &e) {
					t.Fatalf("expected AgentError, got %T", err)
				}
				if e.IsNotFound() || errors.Is(err, ErrNotFound) {
					t.Fatalf("%s: malformed 404 envelope must not satisfy IsNotFound: %+v", tc.name, e)
				}
			})
		}
	})
}

func TestGitHubWriteSkillTimeout(t *testing.T) {
	c := New("https://example.invalid/api/make", "test")
	var want time.Duration
	c.httpClient.Transport = agentTransport(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) > want || time.Until(deadline) < want-time.Second {
			t.Fatalf("incorrect deadline %v, expected %v", time.Until(deadline), want)
		}
		return testResponse(200, `{"code":200,"msg":"ok","data":{}}`), nil
	})
	for _, kind := range []string{"github", "zip_upload", "markdown_upload"} {
		want = 30 * time.Second
		if kind == "github" {
			want = 45 * time.Second
		}
		if _, err := c.WriteSkill(PluginWrite{Source: PluginSource{Kind: kind}}); err != nil {
			t.Fatal(err)
		}
		if c.httpClient.Timeout != 30*time.Second {
			t.Fatal("shared timeout mutated")
		}
	}
	want = 5 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), want)
	defer cancel()
	if _, err := c.WriteSkillContext(ctx, PluginWrite{Source: PluginSource{Kind: "github"}}); err != nil {
		t.Fatal(err)
	}
}
