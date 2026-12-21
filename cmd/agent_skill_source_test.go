package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/skillgithub"
)

var githubSkillLinks = []string{
	"https://github.com/anthropics/skills/tree/main/skills/brand-guidelines",
	"https://github.com/anthropics/skills/blob/main/skills/brand-guidelines/SKILL.md",
	"https://raw.githubusercontent.com/anthropics/skills/main/skills/brand-guidelines/SKILL.md",
}

func TestGitHubSourceSelection(t *testing.T) {
	for _, path := range []string{"owner/repo", "./github.com/o/r", "../test", "/Users/test", "C:\\owner\\repo", "D:/a/b", "\\\\share\\path", "foo\\bar"} {
		src, err := resolveSkillInput(path, "auto")
		if err != nil || src.URL != "" {
			t.Fatalf("not local %q %v", path, err)
		}
	}
	for _, link := range []string{"gh:owner/repo", "github.com/owner/repo", "www.github.com/owner/repo", "https://github.com/owner/repo.git"} {
		src, err := resolveSkillInput(link, "auto")
		if err != nil || src.URL != "https://github.com/owner/repo" {
			t.Fatal(link, err)
		}
	}
	t.Chdir(t.TempDir())
	if _, _, err := localSkillInput("owner/repo", "auto"); err == nil || !strings.Contains(err.Error(), "--source github") {
		t.Fatal(err)
	}
	if err := os.MkdirAll("owner/repo", 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, "owner/repo/SKILL.md", []byte(testSkillText))
	for _, mode := range []string{"local", "auto", "github"} {
		src, err := resolveSkillInput("owner/repo", mode)
		if err != nil || (src.URL != "") != (mode == "github") {
			t.Fatal(mode, err)
		}
	}
	for _, bad := range []string{"gitlab.com/o/canary", "https://gitlab.com/o/canary", "http://github.com/o/canary", "file:///canary", "git@github.com:o/canary", "https://user:canary@github.com/o/r", "https://github.com:444/o/canary", "https://github.com/o/r?token=canary", "https://github.com/o/r/blob/main/canary", "https://github.com/o/r/tree/main/%2e%2e/canary", "https://github.com/o/r/tree/main/%2fcanary", "https://github.com.canary/o/r", "https://github.com/o/r/tree/main/%0acanary"} {
		for _, verb := range []string{"push", "validate"} {
			args := []string{"skill", verb, bad}
			if verb == "push" {
				args = append(args, "--app", "shop", "--appRole", "beta")
			}
			out, err := runWave(t, func(w waveRequest) any { t.Fatal("unexpected Make request"); return nil }, args...)
			if !errors.Is(err, skillgithub.ErrURL) || strings.Contains(out+err.Error(), "canary") {
				t.Fatalf("invalid source exposed or sent: %v", err)
			}
		}
	}
}

func TestGitHubValidate(t *testing.T) {
	t.Setenv("MAKE_ACCESS_TOKEN", "")
	t.Setenv("MAKE_CLI_CONFIG_DIR", t.TempDir())
	sha := strings.Repeat("a", 40)
	pin := strings.Replace(githubSkillLinks[0], "main", sha, 1)
	files := []skillgithub.File{{Path: skillEntry, Data: []byte(testSkillText)}, {Path: "scripts/example", Data: []byte("example")}}
	var fetchErr error
	run := func(link string) (string, error) {
		cmd := skillValidateCommand(func(_ context.Context, src skillgithub.Source) (skillgithub.Package, error) {
			if src.URL != githubSkillLinks[0] {
				t.Fatal(src.URL)
			}
			return skillgithub.Package{Commit: sha, Candidate: skillgithub.Candidate{Subdir: "skills/brand-guidelines", PinnedURL: pin}, Files: files}, fetchErr
		})
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs([]string{link})
		var err error
		out := captureStdout(t, func() { err = cmd.Execute() })
		return out, err
	}
	for _, link := range githubSkillLinks {
		out, err := run(link)
		var got map[string]any
		if err != nil || json.Unmarshal([]byte(out), &got) != nil || got["count"] != float64(2) || got["resolvedCommit"] != sha || got["pinnedUrl"] != pin || got["replaceAllFiles"] != true || got["sourceKind"] != "github" || got["size"] != float64(len(testSkillText)+7) || got["security"] == nil {
			t.Fatal(out, err)
		}
	}
	for _, f := range []skillgithub.File{
		{Path: "secret", Data: []byte("-----BEGIN PRIVATE KEY-----")},
		{Path: "secret", Data: []byte("github_pat_canarysecret")},
		{Path: "SKILL.MD", Data: []byte(testSkillText)},
		{Path: "../outside", Data: []byte("bad")},
		{Path: "big", Data: make([]byte, 5<<20+1)},
	} {
		files[1] = f
		if out, err := run(githubSkillLinks[0]); err == nil || strings.Contains(out+err.Error(), "canary") {
			t.Fatal("unsafe file", err)
		}
	}
	files = files[:1]
	files[0].Data = []byte("no frontmatter")
	if _, err := run(githubSkillLinks[0]); err == nil {
		t.Fatal("missing frontmatter")
	}
	fetchErr = &skillgithub.Subdirs{Candidates: []skillgithub.Candidate{{Subdir: "demo", PinnedURL: pin}}}
	if out, err := run(githubSkillLinks[0]); err == nil || !strings.Contains(out, "github_skill_subdir_required") || !strings.Contains(out, pin) {
		t.Fatal(out, err)
	}
	fetchErr = skillgithub.ErrNetwork
	if _, err := run(githubSkillLinks[0]); err == nil || !strings.Contains(err.Error(), "--dry-run --app") {
		t.Fatal(err)
	}
}

func reviewPackage(seed string, names ...string) *api.PluginPackage {
	p := &api.PluginPackage{EntryPath: skillEntry, SourceType: "github"}
	for _, name := range names {
		p.Files = append(p.Files, api.FileEntry{Path: name, Size: 1, Digest: strings.Repeat(seed, 64), MediaType: "text/plain"})
	}
	p.ManifestDigest = computeManifestDigest(p.Files)
	return p
}

func TestGitHubPush(t *testing.T) {
	old := reviewPackage("a", skillEntry, "gone")
	candidate := reviewPackage("b", skillEntry, "z", "a")
	digest := candidate.ManifestDigest
	for _, link := range githubSkillLinks {
		out, err := runWave(t, func(w waveRequest) any {
			if w.action == "GetResource" {
				if w.body["version"] != float64(2) || !jsonDeepEqual(w.body["expand"], []string{"files"}) {
					t.Fatal(w)
				}
				return api.AgentPluginDefinition{Key: "demo", Type: "skill", Version: 2, Package: old}
			}
			src := w.body["source"].(map[string]any)
			if len(src) != 3 || src["kind"] != "github" || src["url"] != githubSkillLinks[0] || src["expectedManifestDigest"] != digest || w.body["dryRun"] != true {
				t.Fatal(w)
			}
			return map[string]any{"requestId": w.body["requestId"], "status": "ready", "dryRun": true, "sourceKind": "github", "candidate": map[string]any{"package": candidate}}
		}, "skill", "push", link, "--app", "shop", "--dry-run", "--output", "json", "--key", "demo", "--expected-version", "2", "--expected-manifest-digest", digest)
		var result skillReview
		if err != nil || json.Unmarshal([]byte(out), &result) != nil || !result.ReplaceAllFiles || !slices.Equal(result.AddedFiles, []string{"a", "z"}) || !slices.Equal(result.ModifiedFiles, []string{skillEntry}) || !slices.Equal(result.RemovedFiles, []string{"gone"}) {
			t.Fatal(out, err)
		}
	}
	for _, mode := range []string{"publish", "drift", "missing", "block", "conflict", "version", "timeout", "server-drift"} {
		t.Run(mode, func(t *testing.T) {
			writes, reads := 0, 0
			args := []string{"skill", "push", "gh:org/repo", "--app", "shop", "--yes", "--expected-manifest-digest", digest, "--request-id", "reviewed"}
			if mode == "missing" || mode == "version" {
				args = append(args, "--key", "demo", "--expected-version", "2")
			}
			_, err := runWave(t, func(w waveRequest) any {
				id := w.body["requestId"]
				if w.action == "GetResource" {
					return api.AgentPluginDefinition{Key: "demo", Type: "skill", Version: 2, Package: old}
				}
				if w.action == "StatusResource" {
					reads++
				} else {
					src := w.body["source"].(map[string]any)
					if src["expectedManifestDigest"] != digest || src["kind"] != "github" || src["url"] != "https://github.com/org/repo" {
						t.Fatal(w)
					}
					if w.body["dryRun"] == true {
						state := "ready"
						p := *candidate
						switch mode {
						case "drift":
							p.ManifestDigest = strings.Repeat("d", 64)
						case "missing":
							p.Files = nil
						case "block":
							return waveResponse(400, map[string]string{"reason": "skill_security_blocked"}, true)
						case "version":
							return waveResponse(409, map[string]string{"reason": "version_conflict"}, true)
						case "conflict":
							state = "conflict"
						}
						return map[string]any{"requestId": id, "status": state, "dryRun": true, "sourceKind": "github", "candidate": map[string]any{"package": p}}
					}
					writes++
					if mode == "timeout" {
						return context.DeadlineExceeded
					}
					if mode == "server-drift" {
						return waveResponse(409, map[string]string{"reason": "skill_preview_changed"}, true)
					}
				}
				if id != "reviewed" {
					t.Fatal("unexpected request id")
				}
				return map[string]any{"requestId": id, "status": "published", "sourceKind": "github", "plugin": api.AgentPluginDefinition{Key: "demo", Type: "skill", Version: 1, Package: candidate}}
			}, args...)
			if (err == nil) != (mode == "publish") || (writes == 1) != (mode == "publish" || mode == "timeout" || mode == "server-drift") || (reads == 1) != (mode == "publish") {
				t.Fatal(mode, writes, reads, err)
			}
			if mode == "timeout" && (!strings.Contains(err.Error(), "reviewed") || !strings.Contains(mergeCommandErrorContext(err).RecoveryHint, "status reviewed")) {
				t.Fatal(err)
			}
		})
	}
}

func TestGitHubManifest(t *testing.T) {
	h := newManifestHarness(t)
	path, _ := manifestSkillProject(t)
	lock := filepath.Join(filepath.Dir(path), ".make", "agent-skills.lock.json")
	put := func(props string) {
		writeTestFile(t, path, []byte(strings.Replace(skillYAML, "path: ./package", props, 1)))
	}
	for _, props := range []string{"url: null", "url: ''", "path: ./package\n  url: owner/repo", "url: http://github.com/o/r", "url: owner/repo\n  expectedManifestDigest: bad", "path: null"} {
		put(props)
		if _, err := h.run("apply", path, "--dry-run"); err == nil || len(h.calls) > 0 {
			t.Fatal(props, err)
		}
	}
	candidate := reviewPackage("a", skillEntry)
	pin := candidate.ManifestDigest
	put(fmt.Sprintf("url: org/repo\n  expectedManifestDigest: '%s'", pin))
	writes := 0
	h.reply = func(w waveRequest) any {
		plugin := api.AgentPluginDefinition{Key: "demo", Type: "skill", Version: 1, Package: candidate}
		if w.action == "GetResource" {
			return plugin
		}
		if w.action != "StatusResource" {
			src := w.body["source"].(map[string]any)
			if src["kind"] != "github" || src["url"] != "https://github.com/org/repo" || src["expectedManifestDigest"] != pin {
				t.Fatal(w)
			}
			if w.body["dryRun"] == true {
				return map[string]any{"requestId": w.body["requestId"], "dryRun": true, "status": "ready", "sourceKind": "github", "candidate": map[string]any{"package": candidate}}
			}
			writes++
		}
		return map[string]any{"requestId": w.body["requestId"], "status": "published", "sourceKind": "github", "plugin": plugin}
	}
	d := h.compare(path, DiffSummary{Added: 1})
	if d.AgentSkills[0].CandidateDigest != pin {
		t.Fatal(d)
	}
	h.apply(path, "--dry-run")
	if _, err := os.Stat(lock); !os.IsNotExist(err) || writes != 0 {
		t.Fatal("preview modified state")
	}
	h.apply(path)
	h.apply(path)
	if writes != 1 {
		t.Fatal(writes)
	}
	before, err := os.ReadFile(lock)
	if err != nil {
		t.Fatal(err)
	}
	candidate = reviewPackage("b", skillEntry)
	for _, verb := range []string{"diff", "apply"} {
		if _, err := h.run(verb, path); err == nil || !strings.Contains(err.Error(), "skill_preview_changed") {
			t.Fatal(err)
		}
	}
	after, err := os.ReadFile(lock)
	if err != nil || !bytes.Equal(before, after) || writes != 1 {
		t.Fatal("drift changed state")
	}
}
