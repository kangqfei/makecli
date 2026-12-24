// [INPUT]: 本地 Skill 源、忽略规则、文件及归档限制。
// [OUTPUT]: 经共享阻断规则校验的 Markdown 或确定性 ZIP、文件清单。
// [POS]: validate、push 和声明式发布共享本地打包，下载仅复用通用路径保护。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package cmd

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/qfeius/makecli/internal/api"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
	"gopkg.in/yaml.v3"

	"github.com/qfeius/makecli/internal/skillscan"
)

const (
	skillEntry         = "SKILL.md"
	maxSkillEntry      = 256 << 10
	maxPackageFile     = 5 << 20
	maxPackageTotal    = 20 << 20
	maxPackageFiles    = 256
	maxArchiveSegments = 16
	maxPackageZIP      = 5 << 20
	maxArchiveBase64   = 7340032
)

var packageNamePattern = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
var privateKeyPattern = regexp.MustCompile("-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----")

func safePackagePath(path string) error {
	if !fs.ValidPath(path) || path == "." || len(path) > 256 || strings.ContainsAny(path, "\\:") || strings.IndexFunc(path, unicode.IsControl) >= 0 || !filepath.IsLocal(path) {
		return fmt.Errorf("unsafe package path %q", path)
	}
	for _, part := range strings.Split(path, "/") {
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || isDotGitPathPart(part) {
			return fmt.Errorf("unsafe package path %q", path)
		}
	}
	return nil
}

// 本地 zip_upload 遵循 Context 的 splitArchiveSegments；通用插件下载不受 ZIP 规则限制。
func validateSkillArchivePath(name string) error {
	if err := safePackagePath(name); err != nil {
		return err
	}
	parts := strings.Split(name, "/")
	if len(parts) > maxArchiveSegments {
		return fmt.Errorf("unsafe package path %q: exceeds %d segments", name, maxArchiveSegments)
	}
	for _, part := range parts {
		if strings.HasPrefix(part, ".") {
			return fmt.Errorf("unsafe package path %q: hidden path segment", name)
		}
	}
	return nil
}

type packageLimits struct {
	seen  map[string]bool
	total int
	entry bool
}

func (l *packageLimits) add(path string, size int) error {
	if err := safePackagePath(path); err != nil {
		return err
	}
	if l.seen == nil {
		l.seen = map[string]bool{}
	}
	key := cases.Fold().String(norm.NFC.String(path))
	if l.seen[key] {
		return fmt.Errorf("duplicate path %q", path)
	}
	if size < 0 || size > maxPackageFile || path == skillEntry && size > maxSkillEntry || l.total+size > maxPackageTotal || len(l.seen) >= maxPackageFiles {
		return fmt.Errorf("skill limit exceeded at %q (256 files, 256 KiB SKILL.md, 5 MiB/file, 20 MiB total)", path)
	}
	l.seen[key] = true
	l.total += size
	l.entry = l.entry || path == skillEntry
	return nil
}

func excludedPackageName(name string) bool {
	lower := strings.ToLower(name)
	switch lower {
	case ".git", ".svn", ".hg", ".makeignore", ".ds_store", ".ssh", ".aws", ".gnupg", ".npmrc", ".netrc", ".pypirc", ".git-credentials", ".htpasswd", ".authinfo", ".docker", ".kube", "credentials", "credentials.json", "service-account.json", "service_account.json", "secrets.json", "secrets.yaml", "secrets.yml", "id_rsa", "id_ed25519", "id_dsa", "id_ecdsa", "node_modules", "__pycache__", "venv", ".venv", "target", "vendor", "dist", "build":
		return true
	}
	return strings.HasPrefix(lower, ".env") || slices.Contains([]string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore"}, filepath.Ext(lower))
}

func validateMarkdownStructure(raw []byte) error {
	if len(raw) > maxSkillEntry || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return fmt.Errorf("invalid or oversized SKILL.md")
	}
	text := strings.ReplaceAll(strings.TrimPrefix(string(raw), "\ufeff"), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) < 3 || strings.TrimRight(lines[0], " \t") != "---" {
		return fmt.Errorf("SKILL.md requires YAML frontmatter and nonempty instructions")
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t") == "---" {
			end = i
			break
		}
	}
	if end < 1 {
		return fmt.Errorf("SKILL.md requires YAML frontmatter and nonempty instructions")
	}
	front := strings.Join(lines[1:end], "\n")
	body := strings.Join(lines[end+1:], "\n")
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("SKILL.md requires YAML frontmatter and nonempty instructions")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(front), &doc); err != nil || len(doc.Content) != 1 || !safeYAML(doc.Content[0], 0) {
		return fmt.Errorf("invalid SKILL.md frontmatter")
	}
	var meta struct{ Name, Description string }
	if err := doc.Decode(&meta); err != nil || len(meta.Name) > 64 || !packageNamePattern.MatchString(meta.Name) || strings.TrimSpace(meta.Description) == "" || utf8.RuneCountInString(meta.Description) > 4096 {
		return fmt.Errorf("SKILL.md requires a lowercase hyphenated name (1–64) and description (1–4096)")
	}
	return nil
}

func validateMarkdown(raw []byte) error {
	if err := validateMarkdownStructure(raw); err != nil {
		return err
	}
	if err := checkSkillText(skillEntry, raw); err != nil {
		return fmt.Errorf("invalid, sensitive or oversized SKILL.md: %w", err)
	}
	return nil
}

func safeYAML(n *yaml.Node, depth int) bool {
	if depth > 8 || n.Kind == yaml.AliasNode || n.Anchor != "" || n.Style&yaml.TaggedStyle != 0 || n.Kind == yaml.MappingNode && len(n.Content) > 128 {
		return false
	}
	for i, c := range n.Content {
		if n.Kind == yaml.MappingNode && i%2 == 0 && (c.Tag != "!!str" || secretName.MatchString(c.Value)) {
			return false
		}
		if !safeYAML(c, depth+1) {
			return false
		}
	}
	return true
}

func readPackageInput(root *os.Root, name string, limit int) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return nil, fmt.Errorf("invalid or oversized file %q", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err == nil && len(b) > limit {
		return nil, fmt.Errorf("file %q exceeds limit", name)
	}
	return b, err
}

func skillSource(path string) (api.PluginSource, []string, error) {
	root, base, _, err := openNoSymlinkParent(path, false)
	if err != nil {
		return api.PluginSource{}, nil, err
	}
	defer func() { _ = root.Close() }()
	return skillSourceAt(root, base, "")
}

// 声明式清单以 YAML 所在目录为根，检查后仍通过同一个 Root 读取，避免重新按绝对路径打开。
func skillSourceAt(root *os.Root, path, lockFile string) (api.PluginSource, []string, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return api.PluginSource{}, nil, err
	}
	if info.IsDir() {
		dir, err := root.OpenRoot(path)
		if err != nil {
			return api.PluginSource{}, nil, err
		}
		defer func() { _ = dir.Close() }()
		return archiveSkill(dir, lockFile)
	}
	if !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(path), ".md") || excludedPackageName(info.Name()) {
		return api.PluginSource{}, nil, fmt.Errorf("expected a directory or regular .md file")
	}
	raw, err := readPackageInput(root, path, maxSkillEntry)
	if err != nil {
		return api.PluginSource{}, nil, err
	}
	if err := validateMarkdown(raw); err != nil {
		return api.PluginSource{}, nil, err
	}
	return api.PluginSource{Kind: "markdown_upload", FileName: info.Name(), Content: string(raw)}, []string{skillEntry}, nil
}

func archiveSkill(root *os.Root, lockFile string) (api.PluginSource, []string, error) {
	var source api.PluginSource
	ignore, err := readPackageInput(root, ".makeignore", 1<<20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return source, nil, err
	}
	patterns, err := ignorefile.ReadAll(bytes.NewReader(ignore))
	if err != nil {
		return source, nil, err
	}
	matcher, err := patternmatcher.New(patterns)
	if err != nil {
		return source, nil, err
	}
	// YAML 可以把当前目录作为包根，不能把上次 apply 产生的锁文件或其伴随 .lock 打进下一版包。
	var lockEntry string
	if lockFile != "" {
		dir, err := filepath.Abs(root.Name())
		if err != nil {
			return source, nil, err
		}
		lock, err := filepath.Abs(lockFile)
		if err != nil {
			return source, nil, err
		}
		if rel, ok := relPathWithinRoot(root, dir, lock); ok {
			lockEntry = rel
		}
	}
	var limits packageLimits
	var names []string
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	// WalkDir visits entries in lexical order. Neither mtime nor local mode is copied.
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		// 与服务端忽略的 macOS 归档元数据保持一致，不将其计入清单。
		if name == "__MACOSX" || isExcludedSkillLockPath(name, lockEntry) || excludedPackageName(d.Name()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		ignored, err := matcher.MatchesOrParentMatches(name)
		if err != nil {
			return err
		}
		if d.IsDir() {
			// 反向规则可能重新包含子项，此时继续遍历，由每个条目单独匹配。
			if ignored && !matcher.Exclusions() {
				return fs.SkipDir
			}
			return nil
		}
		if ignored || strings.HasPrefix(d.Name(), "._") {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink rejected: %q", name)
		}
		if err := validateSkillArchivePath(name); err != nil {
			return err
		}
		data, err := readPackageInput(root, filepath.FromSlash(name), maxPackageFile)
		if err != nil {
			return err
		}
		if err := checkSkillFile(&limits, name, data); err != nil {
			return err
		}
		header := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)}
		header.SetMode(0600)
		w, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		if _, err = w.Write(data); err != nil {
			return err
		}
		names = append(names, name)
		return nil
	})
	if err != nil {
		return source, nil, err
	}
	if !limits.entry {
		return source, nil, fmt.Errorf("missing root SKILL.md")
	}
	if err := zw.Close(); err != nil {
		return source, nil, err
	}
	if buf.Len() > maxPackageZIP || base64.StdEncoding.EncodedLen(buf.Len()) > maxArchiveBase64 {
		return source, nil, fmt.Errorf("ZIP exceeds 5 MiB or Base64 exceeds 7340032 characters")
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		return source, nil, err
	}
	for _, f := range zr.File {
		if f.UncompressedSize64 > 64<<10 && f.UncompressedSize64 > 40*f.CompressedSize64 {
			return source, nil, fmt.Errorf("compression ratio exceeds server limit for %q", f.Name)
		}
	}
	return api.PluginSource{Kind: "zip_upload", FileName: "skill.zip", Archive: base64.StdEncoding.EncodeToString(buf.Bytes())}, names, nil
}

// relPathWithinRoot 优先基于已打开包根目录的 os.SameFile 对象身份逐级向上定位 lockAbs，
// 避免大小写不敏感文件系统上的包根路径别名（如 ./Package 与 /project/package）使 filepath.Rel 生成 "../..." 而漏排自定义锁文件。
func relPathWithinRoot(root *os.Root, dir, lockAbs string) (string, bool) {
	if dot, err := root.Open("."); err == nil {
		rootInfo, sErr := dot.Stat()
		_ = dot.Close()
		if sErr == nil {
			cur := filepath.Clean(lockAbs)
			var parts []string
			for depth := 0; depth < 4096; depth++ {
				if curInfo, err := os.Stat(cur); err == nil && os.SameFile(rootInfo, curInfo) {
					if len(parts) == 0 {
						return "", false
					}
					slices.Reverse(parts)
					return strings.Join(parts, "/"), true
				}
				parent := filepath.Dir(cur)
				if parent == cur {
					break
				}
				parts = append(parts, filepath.Base(cur))
				cur = parent
			}
		}
	}
	if runtime.GOOS == "darwin" {
		for _, pfx := range []string{"/var/", "/tmp/", "/etc/"} {
			if strings.HasPrefix(lockAbs, pfx) && strings.HasPrefix(dir, "/private"+pfx) {
				lockAbs = "/private" + lockAbs
				break
			}
		}
	}
	if rel, err := filepath.Rel(dir, lockAbs); err == nil {
		slash := filepath.ToSlash(rel)
		if slash != "." && !strings.HasPrefix(slash, "../") && slash != ".." {
			return slash, true
		}
	}
	return "", false
}

func foldPackagePath(s string) string {
	return cases.Fold().String(norm.NFC.String(s))
}

func isExcludedSkillLockPath(name, lockEntry string) bool {
	folded := foldPackagePath(name)
	if folded == ".make/agent-skills.lock.json" || folded == ".make/agent-skills.lock.json.lock" ||
		(strings.HasPrefix(folded, ".make/.agent-skills-") && !strings.Contains(strings.TrimPrefix(folded, ".make/"), "/")) {
		return true
	}
	if lockEntry == "" {
		return false
	}
	foldedLock := foldPackagePath(lockEntry)
	if folded == foldedLock || folded == foldedLock+".lock" {
		return true
	}
	// 自定义锁文件位于包内时，同时排除其所在目录（含大小写不敏感卷上的目录别名）由锁原子写入生成的临时文件 .agent-skills-*。
	lockDir := ""
	if idx := strings.LastIndex(foldedLock, "/"); idx >= 0 {
		lockDir = foldedLock[:idx+1]
	}
	if strings.HasPrefix(folded, lockDir+".agent-skills-") && !strings.Contains(strings.TrimPrefix(folded, lockDir), "/") {
		return true
	}
	return false
}

func writeNewFile(path string, data []byte) error {
	root, base, _, err := openNoSymlinkParent(path, false)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return writeNewFileAt(root, base, data)
}

func writeNewFileAt(root *os.Root, name string, data []byte) error {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = root.Remove(name)
	}
	return err
}

func checkSkillFile(limits *packageLimits, name string, data []byte) error {
	if privateKeyPattern.Match(data) {
		return fmt.Errorf("private key detected in %q", name)
	}
	if name != skillEntry && utf8.Valid(data) {
		if err := checkSkillText(name, data); err != nil {
			return err
		}
	}
	if err := limits.add(name, len(data)); err != nil {
		return err
	}
	if name == skillEntry {
		if err := validateMarkdown(data); err != nil {
			return err
		}
	}
	return nil
}

func checkSkillText(name string, data []byte) error {
	text := string(data)
	if hit := skillscan.Block(name, text); hit != nil {
		return fmt.Errorf("BLOCK %s in %q line %d: %s", hit.Code, name, hit.Line, hit.Message)
	}
	return rejectSecretText(fmt.Sprintf("%q", name), text)
}
