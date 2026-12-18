/**
 * [INPUT]: 依赖 bytes、strings、testing、testing/fstest
 * [OUTPUT]: 覆盖 Read（主文件缺省/子文件/目录列举/未知 skill/未找到/逃逸拒绝）、Names
 * [POS]: skillcontent 模块测试；fstest.MapFS 隔离内容（真实嵌入 FS 的冒烟在根包 embed_test.go）
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package skillcontent

import (
	"bytes"
	"strings"
	"testing"
	"testing/fstest"
)

func testFS() fstest.MapFS {
	return fstest.MapFS{
		"makeui/SKILL.md":                 {Data: []byte("---\nname: makeui\n---\n# makeui\n")},
		"makeui/references/principles.md": {Data: []byte("# Principles")},
		"makeui/references/layout.md":     {Data: []byte("# Layout")},
		"makedsl/SKILL.md":                {Data: []byte("# makedsl\n")},
	}
}

func TestNames(t *testing.T) {
	got := Names(testFS())
	if strings.Join(got, ",") != "makedsl,makeui" {
		t.Fatalf("Names = %v, want [makedsl makeui]", got)
	}
}

func TestReadMainFileByDefault(t *testing.T) {
	for _, target := range []string{"makeui", "makeui/", "makeui/SKILL.md"} {
		res, err := Read(testFS(), target)
		if err != nil {
			t.Fatalf("Read(%q): %v", target, err)
		}
		if !res.IsMain() || res.Skill != "makeui" {
			t.Fatalf("Read(%q) = %+v, want main file of makeui", target, res)
		}
		if !bytes.HasPrefix(res.Content, []byte("---\nname: makeui")) {
			t.Fatalf("Read(%q) content = %q", target, res.Content)
		}
	}
}

func TestReadReference(t *testing.T) {
	res, err := Read(testFS(), "makeui/references/principles.md")
	if err != nil {
		t.Fatal(err)
	}
	if res.IsMain() || res.Path != "references/principles.md" || string(res.Content) != "# Principles" {
		t.Fatalf("got %+v", res)
	}
}

func TestReadDirectoryLists(t *testing.T) {
	res, err := Read(testFS(), "makeui/references")
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != nil || strings.Join(res.Entries, ",") != "layout.md,principles.md" {
		t.Fatalf("got %+v", res)
	}
}

func TestReadUnknownSkillListsEmbedded(t *testing.T) {
	for _, target := range []string{"nope", "", ".", "..", "../makeui", "/makeui", "makeui/../etc"} {
		_, err := Read(testFS(), target)
		if err == nil || !strings.Contains(err.Error(), "embedded skills: makedsl, makeui") {
			t.Fatalf("Read(%q) err = %v, want unknown skill listing", target, err)
		}
	}
}

func TestReadNotFoundListsTopLevel(t *testing.T) {
	_, err := Read(testFS(), "makeui/references/nope.md")
	if err == nil || !strings.Contains(err.Error(), "top-level entries: SKILL.md, references/") {
		t.Fatalf("err = %v", err)
	}
}

// 冒烟：embed 通路真的接上了 submodule——makeui 在，主文件带 frontmatter，references 非空。

func TestAgentManagementGuide(t *testing.T) {
	fsys := fstest.MapFS{"makecli/SKILL.md": {Data: []byte("# makecli")}, "makecli/references/base.md": {Data: []byte("base")}}
	for target, want := range map[string]string{
		"makecli":                                "references/agent-management.md",
		"makecli/references":                     "agent-management.md",
		"makecli/references/agent-management.md": "agent binding remove",
	} {
		r, err := Read(fsys, target)
		if err != nil || !strings.Contains(string(r.Content)+strings.Join(r.Entries, " "), want) {
			t.Errorf("%s: %v", target, err)
		}
	}
	r, err := Read(fsys, "makecli/references/agent-management.md")
	if err != nil || !strings.Contains(string(r.Content), "已满 32 条绑定") || !strings.Contains(string(r.Content), "local plan only") {
		t.Fatalf("agent-management guide missing 32-binding dry-run local plan only note: err=%v", err)
	}
	for _, snippet := range []string{"agent channel feishu register", "agent channel feishu config", "agent channel feishu credential", "agent vault create", "127.0.0.1"} {
		if !strings.Contains(string(r.Content), snippet) {
			t.Errorf("agent-management guide missing %q", snippet)
		}
	}

	// Dedup guard: once upstream make-platform-skills adds ## Make Agent management, Read("makecli") MUST NOT append a duplicate section.
	dedupCases := []struct {
		name       string
		skillMD    string
		wantAppend bool
	}{
		{name: "absent heading appends", skillMD: "# makecli\n\nBody.\n", wantAppend: true},
		{name: "exact H2 skips", skillMD: "# makecli\n\n## Make Agent management\n\nSee guide.\n", wantAppend: false},
		{name: "CRLF H2 skips", skillMD: "# makecli\r\n\r\n## Make Agent management\r\n\r\nSee guide.\r\n", wantAppend: false},
		{name: "closing hashes H2 skips", skillMD: "# makecli\n\n## Make Agent management ##\n", wantAppend: false},
		{name: "extra whitespace H2 skips", skillMD: "# makecli\n\n##  Make   Agent management\n", wantAppend: false},
		{name: "case-insensitive H2 skips", skillMD: "# makecli\n\n## Make Agent Management\n", wantAppend: false},
		{name: "3-space indented H2 skips", skillMD: "# makecli\n\n   ## Make Agent management\n", wantAppend: false},
		{name: "H3 heading still appends", skillMD: "# makecli\n\n### Make Agent management notes\n", wantAppend: true},
		{name: "prose mention still appends", skillMD: "# makecli\n\nSee `## Make Agent management` for details.\n", wantAppend: true},
		{name: "suffixed H2 still appends", skillMD: "# makecli\n\n## Make Agent management FAQ\n", wantAppend: true},
		{name: "unspaced closing hash still appends", skillMD: "# makecli\n\n## Make Agent management#\n", wantAppend: true},
		{name: "backtick fenced code block still appends", skillMD: "# makecli\n\n```md\n## Make Agent management\n```\n", wantAppend: true},
		{name: "tilde fenced code block still appends", skillMD: "# makecli\n\n~~~\n## Make Agent management\n~~~\n", wantAppend: true},
		{name: "4-space indented code block still appends", skillMD: "# makecli\n\n    ## Make Agent management\n", wantAppend: true},
		{name: "tab indented code block still appends", skillMD: "# makecli\n\n\t## Make Agent management\n", wantAppend: true},
	}
	for _, tc := range dedupCases {
		t.Run(tc.name, func(t *testing.T) {
			gotH2 := hasMarkdownH2([]byte(tc.skillMD), "Make Agent management")
			if gotH2 == tc.wantAppend {
				t.Fatalf("hasMarkdownH2(%q) = %v, want %v", tc.skillMD, gotH2, !tc.wantAppend)
			}
			res, err := Read(fstest.MapFS{"makecli/SKILL.md": {Data: []byte(tc.skillMD)}}, "makecli")
			if err != nil {
				t.Fatalf("Read makecli: %v", err)
			}
			appended := len(res.Content) > len(tc.skillMD)
			if appended != tc.wantAppend {
				t.Fatalf("appended=%v, want %v; content:\n%s", appended, tc.wantAppend, string(res.Content))
			}
			if !hasMarkdownH2(res.Content, "Make Agent management") {
				t.Fatalf("result missing effective Make Agent management H2:\n%s", string(res.Content))
			}
		})
	}
}
