// 真实 ZIP、候选清单、写入和回执驱动的声明式生命周期。不会访问真实后端。
package cmd

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qfeius/makecli/internal/api"
)

type skillFixture struct {
	t                    *testing.T
	current              *api.AgentPluginDefinition
	receipt              map[string]any
	ids                  map[string]bool
	published, readbacks int
}

func fixturePackage(t *testing.T, source map[string]any) *api.PluginPackage {
	t.Helper()
	pkg := &api.PluginPackage{EntryPath: skillEntry, SourceType: source["kind"].(string)}
	hash := sha256.New()
	add := func(path string, data []byte) {
		f := api.FileEntry{Path: path, MediaType: "text/plain", Size: len(data), Digest: fmt.Sprintf("%x", sha256.Sum256(data))}
		pkg.Files = append(pkg.Files, f)
		_, _ = fmt.Fprintf(hash, "%s\x00%s\x00%d\x00%s\n", f.Path, f.MediaType, f.Size, f.Digest)
	}
	if pkg.SourceType == "zip_upload" {
		raw, err := base64.StdEncoding.DecodeString(source["archiveBase64"].(string))
		if err != nil {
			t.Fatal(err)
		}
		zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range zr.File {
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			_ = r.Close()
			add(f.Name, data)
		}
	} else {
		add(skillEntry, []byte(source["content"].(string)))
	}
	pkg.ManifestDigest = fmt.Sprintf("%x", hash.Sum(nil))
	return pkg
}

func (s *skillFixture) reply(w waveRequest) any {
	t := s.t
	if w.path != "agent/v1/plugin" {
		t.Fatalf("unexpected Skill route: %s %s", w.path, w.action)
	}
	if w.action == "GetResource" {
		if s.current == nil || w.body["key"] != s.current.Key || w.body["version"] != nil || !jsonDeepEqual(w.body["expand"], []string{"files"}) {
			t.Fatalf("wrong Skill lookup: %+v", w)
		}
		return s.current
	}
	id := w.body["requestId"].(string)
	if w.action == "StatusResource" {
		if s.receipt == nil || id != s.receipt["requestId"] {
			t.Fatal("bad readback")
		}
		s.readbacks++
		return s.receipt
	}
	if s.ids == nil {
		s.ids = map[string]bool{}
	}
	if s.ids[id] || id == "" {
		t.Fatal("missing or reused requestId")
	}
	s.ids[id] = true
	if s.current == nil {
		if w.action != "CreateResource" || w.body["key"] != nil || w.body["type"] != "skill" {
			t.Fatal("unexpected Skill adoption")
		}
	} else if w.action != "UpdateResource" || w.body["key"] != s.current.Key || w.body["expectedVersion"] != float64(s.current.Version) {
		t.Fatal("missing Skill CAS")
	}
	src := w.body["source"].(map[string]any)
	pkg := fixturePackage(t, src)
	if w.body["dryRun"] == true {
		if src["expectedManifestDigest"] != nil {
			t.Fatal("unexpected preview digest")
		}
		return map[string]any{"requestId": id, "dryRun": true, "status": "ready", "sourceKind": src["kind"],
			"candidate": map[string]any{"package": pkg, "name": "退款指南", "description": "demo"},
			"warnings":  []any{map[string]any{"code": "security_caution", "message": "untrusted-canary"}, map[string]any{"code": "other", "message": "warning"}}}
	}
	if w.body["dryRun"] != false || src["expectedManifestDigest"] != pkg.ManifestDigest || s.current != nil && s.current.Package.ManifestDigest == pkg.ManifestDigest {
		t.Fatal("unsafe/duplicate Skill write")
	}
	s.published++
	s.current = &api.AgentPluginDefinition{Key: "skill_remote", Name: "退款指南", Type: "skill", Version: s.published, Package: pkg}
	s.receipt = map[string]any{"requestId": id, "status": "published", "dryRun": false, "sourceKind": src["kind"], "plugin": s.current}
	return s.receipt
}

const testSkillText = "---\nname: refund-guide\ndescription: Refunds\n---\n# Refund guide\n"
const skillYAML = `type: Make.AgentSkill
key: refund_guide
name: 退款指南
appKey: shop
properties:
  path: ./package
`

func manifestSkillProject(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	pkg := filepath.Join(dir, "package")
	if err := os.Mkdir(pkg, 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(pkg, skillEntry), []byte(testSkillText))
	path := filepath.Join(dir, "resources.yaml")
	writeTestFile(t, path, []byte(skillYAML))
	return path, pkg
}

func TestManifestSkillLifecycle(t *testing.T) {
	h := newManifestHarness(t)
	s := &skillFixture{t: t}
	h.reply = s.reply
	path, pkg := manifestSkillProject(t)
	lock := filepath.Join(filepath.Dir(path), ".make", "agent-skills.lock.json")
	writeTestFile(t, filepath.Join(pkg, "remove.txt"), []byte("remove"))
	writeTestFile(t, filepath.Join(pkg, ".makeignore"), []byte("ignored.txt\n"))
	writeTestFile(t, filepath.Join(pkg, "ignored.txt"), []byte("ignore"))
	d := h.compare(path, DiffSummary{Added: 1})
	if !strings.Contains(d.AgentSkills[0].Detail, "added=2") {
		t.Fatal(d)
	}
	if out := h.apply(path, "--dry-run"); !strings.Contains(out, "security warnings=1") || strings.Contains(out, "untrusted-canary") {
		t.Fatal(out)
	}
	if _, err := os.Stat(filepath.Dir(lock)); !os.IsNotExist(err) || s.published != 0 {
		t.Fatal("preview modified state")
	}
	h.apply(path)
	if s.published != 1 || s.readbacks != 1 {
		t.Fatal("missing verified creation")
	}
	raw, err := os.ReadFile(lock)
	if err != nil || !bytes.Contains(raw, []byte("skill_remote")) || bytes.Contains(raw, []byte("test-token")) || bytes.Contains(raw, []byte("Refunds")) || !bytes.Contains(raw, []byte(s.current.Package.ManifestDigest)) {
		t.Fatalf("invalid lock: %v %s", err, raw)
	}
	st, err := os.Stat(lock)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("lock permissions")
	}
	h.compare(path, DiffSummary{Unchanged: 1})
	if out := h.apply(path); !strings.Contains(out, "unchanged") || s.published != 1 {
		t.Fatal(out)
	}
	writeTestFile(t, filepath.Join(pkg, skillEntry), []byte(testSkillText+"updated\n"))
	if err := os.Remove(filepath.Join(pkg, "remove.txt")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(pkg, "new.txt"), []byte("added"))
	d = h.compare(path, DiffSummary{Changed: 1})
	if !strings.Contains(d.AgentSkills[0].Detail, "added=1 modified=1 removed=1, security warnings=1") {
		t.Fatal(d)
	}
	h.apply(path, "--dry-run")
	after, err := os.ReadFile(lock)
	if err != nil || !bytes.Equal(raw, after) || s.published != 1 {
		t.Fatal("dry-run or diff wrote state")
	}
	h.apply(path)
	if s.published != 2 || s.readbacks != 2 {
		t.Fatal("missing verified update")
	}
	h.compare(path, DiffSummary{Unchanged: 1})
	other := filepath.Join(t.TempDir(), "ci", "lock.json")
	writeTestFile(t, path, []byte(skillYAML+"  pluginKey: skill_remote\n"))
	h.apply(path, "--lock-file", other)
	saved, err := loadSkillLock(other)
	if err != nil || len(saved.Scopes) != 1 || s.published != 2 {
		t.Fatal("no-op should refresh lock only", err)
	}
	for _, scope := range saved.Scopes {
		if e := scope["refund_guide"]; e.Version != 2 || e.PluginKey != "skill_remote" || e.ManifestDigest != s.current.Package.ManifestDigest {
			t.Fatal(e)
		}
	}
	writeTestFile(t, path, []byte(skillYAML))
	h.compare(path, DiffSummary{Unchanged: 1}, "--lock-file", other)
}

func TestManifestLockIsolationAndNoClaim(t *testing.T) {
	h := newManifestHarness(t)
	path, _ := manifestSkillProject(t)
	lock := filepath.Join(t.TempDir(), "custom.json")
	s := &skillFixture{t: t}
	h.reply = s.reply
	h.apply(path, "--lock-file", lock)
	args := []string{"--lock-file", lock}
	// 其他作用域同名包的冲突不能用于认领、覆盖或绑定。
	h.reply = func(w waveRequest) any {
		if w.path != "agent/v1/plugin" || w.action != "CreateResource" || w.body["dryRun"] != true || w.body["key"] != nil {
			t.Fatalf("cross-scope match: %+v", w)
		}
		return map[string]any{"status": "conflict", "conflict": map[string]any{"existingKey": "skill_remote", "existingName": "退款指南"}, "dryRun": true, "requestId": w.body["requestId"], "sourceKind": "zip_upload"}
	}
	blocked := func() {
		t.Helper()
		d := h.compare(path, DiffSummary{Added: 1}, args...)
		if !strings.Contains(d.AgentSkills[0].Detail, "conflict") {
			t.Fatal(d)
		}
		if _, err := h.run("apply", path, args...); err == nil || !strings.Contains(err.Error(), "conflict") {
			t.Fatal(err)
		}
	}
	Context = "test"
	blocked()
	Context = "dev"
	MetaServerURL = "https://second.invalid"
	blocked()
	MetaServerURL = "https://example.invalid"
	writeTestFile(t, path, []byte(strings.ReplaceAll(skillYAML, "appKey: shop", "appKey: other")))
	blocked()
	writeTestFile(t, path, []byte(skillYAML))
	oldMeta := h.meta
	h.meta = func(app string) map[string]any {
		m := oldMeta(app)
		m["meta"].(map[string]any)["tenantID"] = "other"
		return m
	}
	blocked()
	h.meta = oldMeta
	h.reply = s.reply
	h.compare(path, DiffSummary{Unchanged: 1}, args...)
	h.reply = func(w waveRequest) any {
		if w.action != "GetResource" {
			t.Fatal("recreated missing Skill")
		}
		return waveResponse(404, nil, false)
	}
	if d := h.compare(path, DiffSummary{Added: 1}, args...); !strings.Contains(d.AgentSkills[0].Detail, "missing_remote") {
		t.Fatal(d)
	}
	if _, err := h.run("apply", path, args...); err == nil || !strings.Contains(err.Error(), "missing_remote") {
		t.Fatal(err)
	}
}

func TestManifestSkillAndAgentReferences(t *testing.T) {
	h := newManifestHarness(t)
	s := &skillFixture{t: t}
	root := t.TempDir()
	dir := filepath.Join(root, "apps", "dsl", "resources")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, appDSLPath), []byte("type: Make.App\nkey: shop\nname: Shop\n"))
	path := filepath.Join(dir, "batch.yaml")
	const agent = `type: Make.Agent
key: assistant
properties:
  model: small
  plugins:
    - skillKey: refund_guide
      enabled: true
      versionPolicy: latest
`
	writeTestFile(t, filepath.Join(dir, "guide.md"), []byte(testSkillText))
	writeTestFile(t, path, []byte(agent+"---\ntype: Make.AgentSkill\nkey: refund_guide\nproperties: {path: ./guide.md}\n"))
	var created map[string]any
	h.reply = func(w waveRequest) any {
		if w.path == "agent/v1/plugin" {
			return s.reply(w)
		}
		if w.path != "agent/v1/agent" {
			t.Fatal(w.path)
		}
		if w.action == "GetResource" {
			if created == nil {
				return waveResponse(404, nil, false)
			}
			return created
		}
		if w.action != "CreateResource" || s.readbacks != 1 || w.body["name"] != "assistant" {
			t.Fatal("wrong order")
		}
		created = w.body
		plugins := created["plugins"].([]any)
		p := plugins[1].(map[string]any)
		if p["pluginKey"] != "skill_remote" || p["skillKey"] != nil || !jsonDeepEqual(p["config"], map[string]any{}) {
			t.Fatal(p)
		}
		p["id"] = "remote_id"
		plugins[0].(map[string]any)["id"] = "model_id"
		return created
	}
	h.compare(path, DiffSummary{Added: 2})
	if out := h.apply(path, "--dry-run"); !strings.Contains(out, "awaiting Skill publication") || created != nil || s.published != 0 {
		t.Fatal(out)
	}
	h.apply(path)
	if _, err := os.Stat(filepath.Join(root, ".make", "agent-skills.lock.json")); err != nil {
		t.Fatal(err)
	}
	h.compare(path, DiffSummary{Unchanged: 2})
	writeTestFile(t, path, []byte(agent))
	h.compare(path, DiffSummary{Unchanged: 1})
	Context = "test"
	if _, err := h.run("diff", path); err == nil || !strings.Contains(err.Error(), "unmapped skillKey") {
		t.Fatal(err)
	}
}

func TestManifestSkillFailureDoesNotRecord(t *testing.T) {
	for _, mode := range []string{"no capability", "blocked", "receipt mismatch", "stale version", "missing get capability"} {
		t.Run(mode, func(t *testing.T) {
			h := newManifestHarness(t)
			path, _ := manifestSkillProject(t)
			lock := filepath.Join(filepath.Dir(path), ".make", "agent-skills.lock.json")
			s := &skillFixture{t: t}
			if mode == "missing get capability" || mode == "stale version" {
				writeTestFile(t, path, []byte(skillYAML+"  pluginKey: skill_remote\n"))
				s.current = &api.AgentPluginDefinition{Key: "skill_remote", Version: 3, Type: "skill", Package: &api.PluginPackage{ManifestDigest: strings.Repeat("a", 64)}}
			}
			h.reply = func(w waveRequest) any {
				if mode == "blocked" {
					return waveResponse(403, map[string]any{"reason": "skill_security_blocked"}, true)
				}
				if mode == "no capability" || mode == "missing get capability" {
					return waveResponse(200, s.reply(w), false)
				}
				if mode == "receipt mismatch" && w.action == "StatusResource" {
					return map[string]any{"requestId": "wrong"}
				}
				return s.reply(w)
			}
			if _, err := h.run("apply", path); err == nil || mode == "blocked" && !strings.Contains(err.Error(), "skill_security_blocked") {
				t.Fatal(err)
			}
			if _, err := os.Stat(lock); !os.IsNotExist(err) {
				t.Fatal("wrote unverified lock")
			}
			if mode != "receipt mismatch" && mode != "stale version" && s.published != 0 {
				t.Fatal("published despite failure")
			}
		})
	}
}

func TestManifestLockDeterminism(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock.json")
	l, err := loadSkillLock(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"zz", "aa"} {
		if err := l.remember("context|origin|tenant|beta", key, skillLockEntry{key, 1, strings.Repeat("f", 64)}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil || !json.Valid(raw) || bytes.Index(raw, []byte("aa")) >= bytes.Index(raw, []byte("zz")) {
		t.Fatal(string(raw))
	}
}

func TestManifestLockInsidePackageAndTenantFallback(t *testing.T) {
	h := newManifestHarness(t)
	dir := testSkillDir(t)
	path := filepath.Join(dir, "package.yml")
	writeTestFile(t, path, []byte(strings.ReplaceAll(skillYAML, "./package", ".")))
	lock := filepath.Join(dir, "ci.lock.json")
	s := &skillFixture{t: t}
	h.meta = func(key string) map[string]any {
		return map[string]any{"key": key, "meta": map[string]any{"appRole": "prod", "pairAppKey": "shop_beta"}}
	}
	valid := true
	h.reply = func(w waveRequest) any {
		if w.path == "user/v1/info" {
			return map[string]any{"valid": valid, "tenant": map[string]any{"id": "tenantA"}}
		}
		return s.reply(w)
	}
	h.apply(path, "--lock-file", lock)
	h.compare(path, DiffSummary{Unchanged: 1}, "--lock-file", lock)
	valid = false
	if _, err := h.run("apply", path, "--lock-file", lock); err == nil || len(h.calls) != 2 {
		t.Fatal("unknown tenant accepted", err)
	}
	writeTestFile(t, lock, []byte(`{"version":1,"scopes":null}`))
	if _, err := h.run("apply", path, "--lock-file", lock); err == nil || len(h.calls) != 0 {
		t.Fatal("malformed lock accepted", err)
	}
}

func TestManifestScopedLockMergesDistinctWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "skills.json")
	load := func() *skillLock {
		l, err := loadSkillLock(path)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	a, b, stale := load(), load(), load()
	entry := skillLockEntry{"remote", 1, strings.Repeat("a", 64)}
	if err := a.remember("dev", "guide", entry); err != nil {
		t.Fatal(err)
	}
	if err := b.remember("test", "guide", entry); err != nil {
		t.Fatal(err)
	}
	entry.Version = 2
	if err := stale.remember("dev", "guide", entry); err == nil {
		t.Fatal("overwrote another writer")
	}
	if current := load(); len(current.Scopes) != 2 || current.Scopes["dev"]["guide"].Version != 1 {
		t.Fatal(current)
	}
}
