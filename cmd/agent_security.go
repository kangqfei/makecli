// [INPUT]: 本地文件路径、结构化配置、提示词/Skill 文本及远端包清单。
// [OUTPUT]: 统一明文凭据检测、逐级无符号链接父目录打开、CWD/祖先 os.SameFile 保护、有界常规文件读取与服务端一致的 manifestDigest 计算。
// [POS]: cmd 模块 Agent/Skill 本地安全与文件边界共享工具层，确保命令式与声明式入口执行同一套本地前置防线。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/qfeius/makecli/internal/api"
)

const (
	maxPromptBytes          = 32768 * utf8.UTFMax
	maxSkillLockBytes       = 1 << 20
	maxPlaceholderScanBytes = 258
)

var (
	secretBearerPrefixRe   = regexp.MustCompile(`(?i)\bbearer\s+`)
	secretAuthHdrPrefixRe  = regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*["']?(?:bearer|basic|token)\s+`)
	placeholderEnvRe       = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_.-]{0,127}\}$`)
	placeholderMustacheRe  = regexp.MustCompile(`^\{\{[ \t]*[A-Za-z_][A-Za-z0-9_.-]{0,127}[ \t]*\}\}$`)
	placeholderAngleRe     = regexp.MustCompile(`^<[A-Za-z][A-Za-z0-9_.-]{0,63}(?: [A-Za-z0-9_.-]{1,63}){0,3}>$`)
	secretBasicTokenRe     = regexp.MustCompile(`(?i)\bbasic\s+([A-Za-z0-9+/=_-]{4,})`)
	secretCookieHdrPattern = regexp.MustCompile(`(?i)\bcookie\s*:\s*[^;\r\n=]+=[^;\r\n]+`)
	secretJWTPattern       = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\b`)
	secretPrefixPattern    = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,}|glpat-[A-Za-z0-9_-]{8,}|xox[baprs]-[A-Za-z0-9_-]{8,}|AKIA[0-9A-Z]{16})\b`)
	secretURLCredPattern   = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s/@]*:[^\s/@]+@[^\s/]+`)
	secretURLPattern       = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	secretAssignPattern    = regexp.MustCompile(`(?i)(?:^|[\s{,"'?&])(?:password|passwd|token|access[_-]?token|refresh[_-]?token|auth[_-]?token|api[_-]?token|api[_-]?key|api[_-]?secret|secret|secret[_-]?key|client[_-]?secret|app[_-]?secret|private[_-]?key|signing[_-]?secret|verification[_-]?token|encrypt[_-]?key|webhook[_-]?secret|session[_-]?token|passphrase)["']?\s*[:=]\s*["']?[A-Za-z0-9._~+/=!@#$%^&*-]{3,}["']?`)
)

// bearerProseStopwords 仅用于放行自然语言句子中紧跟在 "bearer" 后的极短英文功能词（如 "bearer or cookie"、"bearer is"），
// 避免误伤文档同时防止任意 3 字母短凭据（如 "Bearer xyz"）绕过检测。
var bearerProseStopwords = map[string]bool{
	"a": true, "an": true, "and": true, "as": true, "at": true, "by": true,
	"for": true, "in": true, "is": true, "of": true, "on": true, "or": true,
	"the": true, "to": true,
}

// bearerProseNouns 仅包含说明性文档上下文中紧跟在 "bearer" 后的严格小写认证术语名词，
// 不包含 client/server/access/value 等普通词，且只允许在同一行自然语言上下文中生效。
var bearerProseNouns = map[string]bool{
	"token":          true,
	"tokens":         true,
	"auth":           true,
	"authentication": true,
	"authorization":  true,
	"header":         true,
	"headers":        true,
	"scheme":         true,
	"credential":     true,
	"credentials":    true,
}

// containsSecretText 检测说明性文本（Markdown 正文、普通文本附件、提示词）中是否包含明文凭据；
// 允许明确的同一行说明性上下文中的严格小写 "bearer token/auth" 短语与完整结构化占位符（<...>、${...}、{{...}}）。
func containsSecretText(text string) bool {
	return containsSecretWithMode(text, false)
}

// containsSecretConfigValue 检测结构化配置键值（插件 config、--model、声明式配置字段）中的明文凭据；
// 结构化配置不适用自然语言 Bearer 豁免，也不放行任何独立或跨行 Bearer 认证值。
func containsSecretConfigValue(text string) bool {
	return containsSecretWithMode(text, true)
}

func containsSecretWithMode(text string, strictStructured bool) bool {
	return privateKeyPattern.MatchString(text) ||
		containsBearerCredential(text, strictStructured) ||
		containsAuthHeaderCredential(text, strictStructured) ||
		containsBasicCredential(text) ||
		secretCookieHdrPattern.MatchString(text) ||
		secretJWTPattern.MatchString(text) ||
		secretPrefixPattern.MatchString(text) ||
		secretURLCredPattern.MatchString(text) ||
		secretAssignPattern.MatchString(text) ||
		containsSensitiveURLQuery(text)
}

func boundedTail(s string, maxLen int) string {
	if len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}

func containsAuthHeaderCredential(text string, strictStructured bool) bool {
	for offset := 0; offset < len(text); {
		loc := secretAuthHdrPrefixRe.FindStringIndex(text[offset:])
		if loc == nil {
			break
		}
		start, end := offset+loc[0], offset+loc[1]
		offset = end
		if start > 0 && isASCIIWordChar(text[start-1]) {
			continue
		}
		hasNewline := strings.ContainsAny(text[start:end], "\r\n")
		rest := boundedTail(text[end:], maxPlaceholderScanBytes)
		openQuote := headerOpeningQuote(text, start, end)
		val := extractAuthHeaderCandidate(rest, openQuote)
		if val == "" {
			continue
		}
		if strictStructured || hasNewline {
			return true
		}
		if isCompletePlaceholder(val) {
			continue
		}
		return true
	}
	return false
}

func headerOpeningQuote(text string, start, end int) byte {
	prefix := text[start:end]
	if sep := strings.IndexAny(prefix, ":="); sep >= 0 {
		afterSep := strings.TrimLeft(prefix[sep+1:], " \t\r\n")
		if len(afterSep) > 0 && (afterSep[0] == '"' || afterSep[0] == '\'') {
			return afterSep[0]
		}
	}
	if start > 0 {
		switch text[start-1] {
		case '"', '\'', '`':
			return text[start-1]
		}
	}
	return 0
}

func extractAuthHeaderCandidate(rest string, openQuote byte) string {
	if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
		rest = rest[:nl]
	}
	if rest == "" {
		return ""
	}
	if openQuote != 0 {
		if closeIdx := strings.IndexByte(rest, openQuote); closeIdx >= 0 {
			rest = rest[:closeIdx]
		}
		return strings.TrimSpace(rest)
	}
	if rest[0] == '"' || rest[0] == '\'' {
		q := rest[0]
		inner := rest[1:]
		if closeIdx := strings.IndexByte(inner, q); closeIdx >= 0 {
			return strings.TrimSpace(inner[:closeIdx])
		}
		return strings.TrimSpace(inner)
	}
	if cut := strings.IndexAny(rest, ",;\x60\"'"); cut >= 0 {
		rest = rest[:cut]
	}
	return strings.TrimSpace(rest)
}

func containsBearerCredential(text string, strictStructured bool) bool {
	for offset := 0; offset < len(text); {
		loc := secretBearerPrefixRe.FindStringIndex(text[offset:])
		if loc == nil {
			break
		}
		start, end := offset+loc[0], offset+loc[1]
		offset = end
		// 正则使用切片 text[offset:] 搜索时，切片起点可能落在单词中间（如 "nonbearer "）；
		// 显式核验 start 之前不是 ASCII 单词字符，保持与完整字符串上的 \b 语义完全一致。
		if start > 0 && isASCIIWordChar(text[start-1]) {
			continue
		}
		hasNewline := strings.ContainsAny(text[start:end], "\r\n")
		rest := boundedTail(text[end:], maxPlaceholderScanBytes)
		if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
			rest = rest[:nl]
		}
		if !strictStructured && !hasNewline && startsWithCompletePlaceholder(rest) {
			continue
		}
		tok := leadingBearerToken(text, start, rest)
		if tok == "" {
			continue
		}
		if strictStructured || hasNewline {
			return true
		}
		if isBearerProseContext(text, start, tok) {
			continue
		}
		return true
	}
	return false
}

func isASCIIWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func leadingBearerToken(text string, start int, rest string) string {
	if rest == "" {
		return ""
	}
	// 字符串字面量拼接（如 'Bearer ' + accessToken）或空值闭合引号（如 "Authorization: Bearer "）不视作明文凭据。
	if rest[0] == '\'' || rest[0] == '"' {
		if (start > 0 && text[start-1] == rest[0]) || len(rest) == 1 || strings.IndexByte(" \t\r\n,;)]}+", rest[1]) >= 0 {
			return ""
		}
		rest = rest[1:]
	}
	idx := strings.IndexAny(rest, " \t\"'`,;")
	if idx < 0 {
		return rest
	}
	return rest[:idx]
}

func isCompletePlaceholder(s string) bool {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ".,;:)")
	if placeholderEnvRe.MatchString(s) || placeholderMustacheRe.MatchString(s) {
		return true
	}
	if placeholderAngleRe.MatchString(s) {
		return strings.TrimSpace(s[1:len(s)-1]) != ""
	}
	return false
}

func startsWithCompletePlaceholder(rest string) bool {
	if rest == "" {
		return false
	}
	var end int
	switch {
	case strings.HasPrefix(rest, "<"):
		idx := strings.IndexByte(rest, '>')
		if idx <= 1 {
			return false
		}
		if !placeholderAngleRe.MatchString(rest[:idx+1]) || strings.TrimSpace(rest[1:idx]) == "" {
			return false
		}
		end = idx + 1
	case strings.HasPrefix(rest, "${"):
		idx := strings.IndexByte(rest, '}')
		if idx <= 2 || !placeholderEnvRe.MatchString(rest[:idx+1]) {
			return false
		}
		end = idx + 1
	case strings.HasPrefix(rest, "{{"):
		idx := strings.Index(rest, "}}")
		if idx <= 2 || !placeholderMustacheRe.MatchString(rest[:idx+2]) {
			return false
		}
		end = idx + 2
	default:
		return false
	}
	if end == len(rest) {
		return true
	}
	switch rest[end] {
	case ' ', '\t', '"', '\'', '`', ',', ';', '.', ')', ']', '}':
		return true
	default:
		return false
	}
}

func prevSameLineNonSpace(text string, pos int) (byte, bool) {
	for i := pos - 1; i >= 0; i-- {
		switch text[i] {
		case ' ', '\t':
			continue
		case '\r', '\n':
			return 0, false
		default:
			return text[i], true
		}
	}
	return 0, false
}

func isBearerProseContext(text string, start int, tok string) bool {
	prev, ok := prevSameLineNonSpace(text, start)
	if !ok {
		return false
	}
	switch prev {
	case ':', '=', '"', '\'', '{', '[', ',':
		return false
	}
	word := strings.TrimRight(tok, ".,;:)")
	if word == "" || !isAllLowerASCIIAlpha(word) {
		return false
	}
	if len(word) < 4 {
		return bearerProseStopwords[word]
	}
	return bearerProseNouns[word]
}

func isAllLowerASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return len(s) > 0
}

// containsBasicCredential 识别长 Base64 Basic 令牌以及可解码为 RFC 7617 "user:pass" 形态的短 Basic 凭据（如 "Basic dTpw"），
// 同时避免误伤普通英文文档中的 "Basic setup"/"Basic guide"。
func containsBasicCredential(text string) bool {
	for _, m := range secretBasicTokenRe.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		tok := m[1]
		if len(tok) >= 16 && strings.Trim(tok, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=") == "" {
			return true
		}
		if decoded, ok := decodeBase64Flexible(tok); ok && utf8.Valid(decoded) && bytes.IndexByte(decoded, ':') >= 0 {
			return true
		}
	}
	return false
}

func decodeBase64Flexible(s string) ([]byte, bool) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) > 0 {
			return b, true
		}
	}
	return nil, false
}

func containsSensitiveURLQuery(text string) bool {
	for _, raw := range secretURLPattern.FindAllString(text, -1) {
		raw = strings.TrimRight(raw, ".,;)]}")
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if u.User != nil {
			return true
		}
		if u.RawQuery == "" {
			continue
		}
		for k, vals := range u.Query() {
			if !isSensitiveQueryKey(k) {
				continue
			}
			for _, v := range vals {
				if strings.TrimSpace(v) != "" {
					return true
				}
			}
		}
	}
	return false
}

func isSensitiveQueryKey(name string) bool {
	norm := strings.NewReplacer("-", "", "_", "").Replace(strings.ToLower(strings.TrimSpace(name)))
	switch norm {
	case "token", "accesstoken", "refreshtoken", "idtoken", "authtoken", "apitoken", "apikey", "secret", "clientsecret", "appsecret", "password", "passwd", "auth", "authorization", "cookie", "signature", "sig", "key":
		return true
	}
	return strings.Contains(norm, "token") || strings.Contains(norm, "secret") || strings.Contains(norm, "password") || strings.Contains(norm, "apikey")
}

// rejectSecretText 返回不含敏感原文的安全错误，确保凭据 canary 不会出现在错误消息或网络请求中。
func rejectSecretText(location, text string) error {
	if containsSecretText(text) {
		return fmt.Errorf("plaintext credential detected in %s", location)
	}
	return nil
}

// rejectSecretConfigValue 对结构化单值参数（如 --model）执行严格凭据检测，不放行自然语言 Bearer 豁免。
func rejectSecretConfigValue(location, text string) error {
	if containsSecretConfigValue(text) {
		return fmt.Errorf("plaintext credential detected in %s", location)
	}
	return nil
}

func validatePromptText(location, prompt string) error {
	if !utf8.ValidString(prompt) || strings.IndexByte(prompt, 0) >= 0 {
		return fmt.Errorf("%s must be valid UTF-8 text", location)
	}
	if utf8.RuneCountInString(prompt) > 32768 {
		return fmt.Errorf("%s exceeds 32768 characters", location)
	}
	return rejectSecretText(location, prompt)
}

func readRegularFileBounded(path string, maxBytes int) ([]byte, error) {
	root, base, _, err := openNoSymlinkParent(path, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return readPackageInput(root, base, maxBytes)
}

func readPromptFile(path string) (string, error) {
	raw, err := readRegularFileBounded(path, maxPromptBytes)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", fmt.Errorf("prompt file must be valid UTF-8 text")
	}
	prompt := string(raw)
	if err := validatePromptText("prompt file", prompt); err != nil {
		return "", err
	}
	return prompt, nil
}

// hfsIgnoredDotGitCodepoints 对应 HFS+ 路径规范化会忽略的零宽/格式控制字符，用于拦截变形的 .git 路径分量。
var hfsIgnoredDotGitCodepoints = map[rune]struct{}{
	0x200c: {}, 0x200d: {}, 0x200e: {}, 0x200f: {},
	0x202a: {}, 0x202b: {}, 0x202c: {}, 0x202d: {}, 0x202e: {},
	0x206a: {}, 0x206b: {}, 0x206c: {}, 0x206d: {}, 0x206e: {}, 0x206f: {},
	0xfeff: {},
}

// isDotGitPathPart 识别 .git 及其 NTFS（git~1、尾点/尾空格、Alternate Data Stream）与 HFS+ 零宽字符变形，
// 放行 .github / .gitignore / .gitmodules 等合法名称。
func isDotGitPathPart(part string) bool {
	if isNTFSDotGitPart(part) || isHFSDotGitPart(part) {
		return true
	}
	return false
}

func isNTFSDotGitPart(part string) bool {
	lower := strings.ToLower(part)
	var i int
	switch {
	case strings.HasPrefix(lower, ".git"):
		i = 4
	case strings.HasPrefix(lower, "git~1"):
		i = 5
	default:
		return false
	}
	for ; i < len(lower); i++ {
		c := lower[i]
		if c == ':' {
			return true
		}
		if c != '.' && c != ' ' {
			return false
		}
	}
	return true
}

func isHFSDotGitPart(part string) bool {
	var filtered [5]byte
	n := 0
	for _, r := range part {
		if _, skip := hfsIgnoredDotGitCodepoints[r]; skip {
			continue
		}
		if r > 127 || n >= len(filtered) {
			return false
		}
		b := byte(r)
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		filtered[n] = b
		n++
	}
	return n == 4 && string(filtered[:4]) == ".git"
}

func sameAsSiblingDotGit(parentRoot *os.Root, info os.FileInfo) bool {
	if parentRoot == nil || info == nil {
		return false
	}
	dotGitInfo, err := parentRoot.Lstat(".git")
	return err == nil && os.SameFile(info, dotGitInfo)
}

// openNoSymlinkParent 从卷根逐级检查并打开 path 的父目录为 *os.Root，拒绝任意中间符号链接。
// 在 macOS 上仅豁免系统顶层别名 /var -> private/var、/tmp -> private/tmp、/etc -> private/etc，
// 其余所有用户可见的父目录符号链接一律拒绝。
func openNoSymlinkParent(path string, createMissing bool) (*os.Root, string, string, error) {
	return openNoSymlinkParentOpts(path, createMissing, false)
}

// openNoSymlinkParentRejectingDotGit 与 openNoSymlinkParent 相同，同时在逐级遍历目录时拒绝任何 .git 名称变体
// 以及通过文件系统别名（如 Windows 8.3 短文件名）与同级 .git 指向同一文件对象的目录。
func openNoSymlinkParentRejectingDotGit(path string, createMissing bool) (*os.Root, string, string, error) {
	return openNoSymlinkParentOpts(path, createMissing, true)
}

func openNoSymlinkParentOpts(path string, createMissing, rejectDotGit bool) (*os.Root, string, string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, "", "", err
	}
	clean := filepath.Clean(abs)
	parentDir := filepath.Dir(clean)
	baseName := filepath.Base(clean)
	if clean == parentDir {
		return nil, "", "", fmt.Errorf("unsafe root path %q", path)
	}
	if rejectDotGit && isDotGitPathPart(baseName) {
		return nil, "", "", fmt.Errorf("unsafe output directory")
	}
	root, resolvedDir, err := openNoSymlinkDirOpts(parentDir, createMissing, rejectDotGit)
	if err != nil {
		return nil, "", "", err
	}
	return root, baseName, resolvedDir, nil
}

// openNoSymlinkDir 从卷根逐级打开目录 dir 为 *os.Root，禁止任何路径分量经过符号链接。
func openNoSymlinkDir(dir string, createMissing bool) (*os.Root, string, error) {
	return openNoSymlinkDirOpts(dir, createMissing, false)
}

func openNoSymlinkDirOpts(dir string, createMissing, rejectDotGit bool) (*os.Root, string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, "", err
	}
	clean := filepath.Clean(abs)
	vol := filepath.VolumeName(clean)
	rootPath := vol + string(os.PathSeparator)
	rest := strings.TrimPrefix(clean, rootPath)

	cur, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, "", err
	}
	resolved := rootPath
	if rest == "" {
		return cur, resolved, nil
	}

	parts := strings.Split(rest, string(os.PathSeparator))
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if rejectDotGit && isDotGitPathPart(part) {
			_ = cur.Close()
			return nil, "", fmt.Errorf("unsafe output directory")
		}
		if i == 0 && runtime.GOOS == "darwin" && isDarwinRootAlias(part) {
			next, nextResolved, err := stepNoSymlink(cur, resolved, "private", false, rejectDotGit)
			if err != nil {
				_ = cur.Close()
				return nil, "", err
			}
			_ = cur.Close()
			cur, resolved = next, nextResolved
		}
		next, nextResolved, err := stepNoSymlink(cur, resolved, part, createMissing, rejectDotGit)
		if err != nil {
			_ = cur.Close()
			return nil, "", err
		}
		_ = cur.Close()
		cur, resolved = next, nextResolved
	}
	return cur, resolved, nil
}

func isDarwinRootAlias(top string) bool {
	if top != "var" && top != "tmp" && top != "etc" {
		return false
	}
	target, err := os.Readlink("/" + top)
	return err == nil && target == "private/"+top
}

func stepNoSymlink(cur *os.Root, resolved, part string, createMissing, rejectDotGit bool) (*os.Root, string, error) {
	info, err := cur.Lstat(part)
	if errors.Is(err, os.ErrNotExist) && createMissing {
		if mkErr := cur.Mkdir(part, 0700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, "", mkErr
		}
		info, err = cur.Lstat(part)
	}
	if err != nil {
		return nil, "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, "", fmt.Errorf("symlink rejected in path: %q", part)
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("expected directory in path: %q", part)
	}
	if rejectDotGit && sameAsSiblingDotGit(cur, info) {
		return nil, "", fmt.Errorf("unsafe output directory")
	}
	next, err := cur.OpenRoot(part)
	if err != nil {
		return nil, "", err
	}
	return next, filepath.Join(resolved, part), nil
}

// isCWDOrAncestor 通过 os.SameFile 同时核对当前进程真实物理目录链（. / .. / ../..）与逻辑路径祖先，
// 防止逻辑 $PWD 符号链接别名、大小写不敏感文件系统或父目录别名绕过保护。
// 若祖先检查本身无法完成，按 fail-closed 返回错误阻止破坏性覆盖。
func isCWDOrAncestor(target string) (bool, error) {
	clean := filepath.Clean(target)
	if clean == filepath.Dir(clean) {
		return true, nil
	}
	destInfo, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return isCWDOrAncestorInfo(destInfo)
}

// isCWDOrAncestorInfo 使用已通过锚定父目录句柄取得的 FileInfo 核验目标是否为当前工作目录或其任意物理/逻辑祖先，
// 避免在提交或清理前重新解析字符串路径。
func isCWDOrAncestorInfo(destInfo os.FileInfo) (bool, error) {
	if destInfo == nil {
		return false, nil
	}
	// 1) 从真实打开的当前工作目录出发沿物理 ".." 逐级向上枚举至卷根，不依赖逻辑 $PWD。
	rel := "."
	var prevInfo os.FileInfo
	for depth := 0; depth < 4096; depth++ {
		ancInfo, statErr := os.Stat(rel)
		if statErr != nil {
			return true, fmt.Errorf("verify physical working directory ancestry: %w", statErr)
		}
		if os.SameFile(destInfo, ancInfo) {
			return true, nil
		}
		if prevInfo != nil && os.SameFile(prevInfo, ancInfo) {
			break
		}
		prevInfo = ancInfo
		rel = filepath.Join(rel, "..")
	}

	// 2) 同时比对逻辑 cwd 与 EvalSymlinks 解析后的物理路径祖先，覆盖任意路径别名。
	cwd, err := os.Getwd()
	if err != nil {
		return true, fmt.Errorf("resolve current working directory: %w", err)
	}
	rootsToCheck := []string{filepath.Clean(cwd)}
	if realCWD, evalErr := filepath.EvalSymlinks(cwd); evalErr == nil {
		rootsToCheck = append(rootsToCheck, filepath.Clean(realCWD))
	}
	for _, start := range rootsToCheck {
		for dir := start; ; dir = filepath.Dir(dir) {
			ancInfo, statErr := os.Stat(dir)
			if statErr != nil {
				return true, fmt.Errorf("verify working directory ancestor %q: %w", dir, statErr)
			}
			if os.SameFile(destInfo, ancInfo) {
				return true, nil
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
		}
	}
	return false, nil
}

// computeManifestDigest 与服务端 agent-context-service 的 ComputeManifestDigest 完全一致。
func computeManifestDigest(files []api.FileEntry) string {
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b api.FileEntry) int {
		return strings.Compare(a.Path, b.Path)
	})
	h := sha256.New()
	for _, file := range sorted {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\x00%s\n", file.Path, file.MediaType, file.Size, file.Digest)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
