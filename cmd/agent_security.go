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
	maxPromptBytes    = 32768 * utf8.UTFMax
	maxSkillLockBytes = 1 << 20
)

var (
	secretBearerTokenRe    = regexp.MustCompile(`(?i)\bbearer\s+([A-Za-z0-9._~+/=-]{4,})`)
	secretAuthHdrPattern   = regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*["']?(?:bearer|basic|token)\s+[^\s"',;<${]+`)
	secretBasicTokenRe     = regexp.MustCompile(`(?i)\bbasic\s+([A-Za-z0-9+/=_-]{4,})`)
	secretCookieHdrPattern = regexp.MustCompile(`(?i)\bcookie\s*:\s*[^;\r\n=]+=[^;\r\n]+`)
	secretJWTPattern       = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\b`)
	secretPrefixPattern    = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,}|glpat-[A-Za-z0-9_-]{8,}|xox[baprs]-[A-Za-z0-9_-]{8,}|AKIA[0-9A-Z]{16})\b`)
	secretURLCredPattern   = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s/@]*:[^\s/@]+@[^\s/]+`)
	secretURLPattern       = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	secretAssignPattern    = regexp.MustCompile(`(?i)(?:^|[\s{,"'?&])(?:password|passwd|token|access[_-]?token|refresh[_-]?token|auth[_-]?token|api[_-]?token|api[_-]?key|api[_-]?secret|secret|secret[_-]?key|client[_-]?secret|app[_-]?secret|private[_-]?key|signing[_-]?secret|verification[_-]?token|encrypt[_-]?key|webhook[_-]?secret|session[_-]?token|passphrase)["']?\s*[:=]\s*["']?[A-Za-z0-9._~+/=!@#$%^&*-]{3,}["']?`)
)

// bearerProseTerms 排除自然语言认证说明中紧跟在 "bearer" 后的常规英文名词（如 "bearer token"、"bearer auth"），
// 避免误伤合法文档与仓库内置 Skill，同时保留对真实短令牌（如 "Bearer abcde"）的拦截。
var bearerProseTerms = map[string]bool{
	"token": true, "tokens": true, "auth": true, "authentication": true, "authorization": true,
	"header": true, "headers": true, "scheme": true, "credential": true, "credentials": true,
	"format": true, "prefix": true, "string": true, "value": true, "mode": true, "flow": true,
	"type": true, "access": true, "only": true, "based": true, "request": true, "requests": true,
	"client": true, "server": true,
}

// containsSecretText 检测文本（配置键/值、Markdown 正文、普通文本附件、提示词、各协议 URL userinfo/查询参数）中是否包含常见明文凭据。
func containsSecretText(text string) bool {
	return privateKeyPattern.MatchString(text) ||
		containsBearerCredential(text) ||
		secretAuthHdrPattern.MatchString(text) ||
		containsBasicCredential(text) ||
		secretCookieHdrPattern.MatchString(text) ||
		secretJWTPattern.MatchString(text) ||
		secretPrefixPattern.MatchString(text) ||
		secretURLCredPattern.MatchString(text) ||
		secretAssignPattern.MatchString(text) ||
		containsSensitiveURLQuery(text)
}

func containsBearerCredential(text string) bool {
	for _, m := range secretBearerTokenRe.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		word := strings.TrimRight(strings.ToLower(m[1]), ".,;:)")
		if !bearerProseTerms[word] {
			return true
		}
	}
	return false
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

// openNoSymlinkParent 从卷根逐级检查并打开 path 的父目录为 *os.Root，拒绝任意中间符号链接。
// 在 macOS 上仅豁免系统顶层别名 /var -> private/var、/tmp -> private/tmp、/etc -> private/etc，
// 其余所有用户可见的父目录符号链接一律拒绝。
func openNoSymlinkParent(path string, createMissing bool) (*os.Root, string, string, error) {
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
	root, resolvedDir, err := openNoSymlinkDir(parentDir, createMissing)
	if err != nil {
		return nil, "", "", err
	}
	return root, baseName, resolvedDir, nil
}

// openNoSymlinkDir 从卷根逐级打开目录 dir 为 *os.Root，禁止任何路径分量经过符号链接。
func openNoSymlinkDir(dir string, createMissing bool) (*os.Root, string, error) {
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
		if i == 0 && runtime.GOOS == "darwin" && isDarwinRootAlias(part) {
			next, nextResolved, err := stepNoSymlink(cur, resolved, "private", false)
			if err != nil {
				_ = cur.Close()
				return nil, "", err
			}
			_ = cur.Close()
			cur, resolved = next, nextResolved
		}
		next, nextResolved, err := stepNoSymlink(cur, resolved, part, createMissing)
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

func stepNoSymlink(cur *os.Root, resolved, part string, createMissing bool) (*os.Root, string, error) {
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
