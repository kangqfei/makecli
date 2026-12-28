// [INPUT]: 本地 Skill 目录及进程内模拟的插件 API。
// [OUTPUT]: 校验 ZIP 路径限制、离线拒绝和发布/删除单对象输出。
// [POS]: #7398 命令级回归，不调用真实服务。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package cmd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLocalSkillArchivePaths(t *testing.T) {
	for _, name := range []string{"../outside", "x/../y", "x/./y", "x//y", "/absolute", "x\\y", "x\ny", "x\x00y", strings.Repeat("a/", 16) + "z"} {
		if validateSkillArchivePath(name) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, name := range []string{"..hidden_evil.txt", ".hidden", "references/.hidden/demo.md", "references/..dir/file", strings.Repeat("a/", 16) + "z"} {
		t.Run(name, func(t *testing.T) {
			dir := testSkillDir(t)
			file := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte("example"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"skill", "validate", dir}, {"skill", "push", dir, "--app", "shop", "--dry-run", "--output", "json"}} {
				out, _, err := runAgentWithRootFlags(t, func(w waveRequest) any { t.Fatalf("unexpected network request %s", w.action); return nil }, args...)
				if err == nil || !strings.Contains(err.Error(), name) || out != "" {
					t.Fatalf("%v: stdout=%q err=%v", args, out, err)
				}
			}
		})
	}
	dir := testSkillDir(t)
	allowed := strings.Repeat("a/", 15) + "file..txt"
	for _, name := range []string{allowed, ".makeignore", ".excluded", "__MACOSX/junk", "sub/._resource", "sub/.DS_Store"} {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(".excluded\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	_, files, err := skillSource(dir)
	if err != nil || !slices.Equal(files, []string{skillEntry, allowed}) {
		t.Fatalf("files=%v err=%v", files, err)
	}
}

func TestSkillSingleJSONResult(t *testing.T) {
	dir := testSkillDir(t)
	digest := strings.Repeat("a", 64)
	pkg := map[string]any{"manifestDigest": digest, "entryPath": skillEntry}
	reply := func(w waveRequest) any {
		switch w.action {
		case "GetResource":
			return map[string]any{"key": "demo", "type": "skill", "version": 1, "usage": map[string]any{"count": 1, "impactDigest": digest}}
		case "DeleteResource":
			return map[string]any{"key": "demo", "deletedVersion": 1}
		case "CreateResource", "StatusResource":
			if w.body["dryRun"] == true {
				return map[string]any{"dryRun": true, "requestId": w.body["requestId"], "sourceKind": "zip_upload", "status": "ready", "candidate": map[string]any{"package": pkg}}
			}
			return map[string]any{"requestId": w.body["requestId"], "status": "published", "plugin": map[string]any{"key": "demo", "type": "skill", "version": 1, "package": pkg}}
		default:
			t.Fatalf("unexpected action %s", w.action)
			return nil
		}
	}
	for _, tc := range []struct {
		name     string
		args     []string
		key      string
		want     any
		progress []string
	}{
		{"push", []string{"push", dir, "--yes"}, "status", "published", []string{`"dryRun":true`, "Publishing requestId="}},
		{"delete", []string{"delete", "demo", "--expected-version", "1", "--yes"}, "deletedVersion", float64(1), []string{"impactDigest"}},
		{"dry-run", []string{"push", dir, "--dry-run"}, "status", "ready", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"skill"}, tc.args...)
			out, diag, err := runAgentWithRootFlags(t, reply, append(args, "--app", "shop", "--output", "json")...)
			if err != nil {
				t.Fatal(err)
			}
			var obj map[string]any
			if err := json.Unmarshal([]byte(out), &obj); err != nil || obj[tc.key] != tc.want {
				t.Fatalf("expected one result object: %q, err=%v", out, err)
			}
			for _, marker := range tc.progress {
				if !strings.Contains(diag, marker) || strings.Contains(out, marker) {
					t.Fatalf("misrouted %s: stdout=%s stderr=%s", marker, out, diag)
				}
			}
			// jq 默认会接受连续多个 JSON 值，必须用 slurp 同时核对数量和类型。
			if jq, err := exec.LookPath("jq"); err == nil {
				proc := exec.Command(jq, "-es", `length == 1 and (.[0] | type == "object")`)
				proc.Stdin = strings.NewReader(out)
				if msg, err := proc.CombinedOutput(); err != nil {
					t.Fatalf("jq: %s %v", msg, err)
				}
			}
		})
	}
}
