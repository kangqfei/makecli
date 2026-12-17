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
	secretBearerPrefixRe   = regexp.MustCompile(`(?i)\bbearer\s+`)
	secretAuthHdrPrefixRe  = regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*["']?\s*(?:bearer|basic|token)\s+`)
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

type codeSpanTracker struct {
	pos     int
	openLen int // 0 表示不在 Markdown 行内代码段内；>0 表示当前开启定界符的连续反引号长度
}

// advanceTo 单向推进至 target，按 CommonMark §6.1 定界符长度规则追踪行内代码反引号配对；
// 换行时重置，代码段外忽略反斜杠转义（\\ 与 \`），保证严格 O(N) 线性时间。
func (t *codeSpanTracker) advanceTo(text string, target int) int {
	for t.pos < target && t.pos < len(text) {
		switch text[t.pos] {
		case '\r', '\n':
			t.openLen = 0
			t.pos++
		case '\\':
			if t.openLen == 0 && t.pos+1 < len(text) && (text[t.pos+1] == '\\' || text[t.pos+1] == '`') {
				t.pos += 2
				continue
			}
			t.pos++
		case '`':
			runStart := t.pos
			for t.pos < len(text) && text[t.pos] == '`' {
				t.pos++
			}
			runLen := t.pos - runStart
			switch t.openLen {
			case 0:
				t.openLen = runLen
			case runLen:
				t.openLen = 0
			}
		default:
			t.pos++
		}
	}
	return t.openLen
}

func backtickRunLen(text string, pos int) int {
	n := 0
	for pos+n < len(text) && text[pos+n] == '`' {
		n++
	}
	return n
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// isCJKSentencePunctuation 仅包含中文普通句读标点（不含成对闭合括号，后者需走配对与后续边界校验）。
func isCJKSentencePunctuation(r rune) bool {
	switch r {
	case '。', '，', '；', '、', '！', '？', '：':
		return true
	default:
		return false
	}
}

func isCJKClosingBracket(r rune) bool {
	switch r {
	case '）', '】', '》', '」', '』':
		return true
	default:
		return false
	}
}

func isCJKHanOrSentence(r rune) bool {
	return isCJKSentencePunctuation(r) || (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF)
}

func matchingOpenRune(closeRune rune) rune {
	switch closeRune {
	case ')':
		return '('
	case ']':
		return '['
	case '}':
		return '{'
	case '）':
		return '（'
	case '】':
		return '【'
	case '》':
		return '《'
	case '」':
		return '「'
	case '』':
		return '『'
	default:
		return 0
	}
}

// isHardProseTerminator 判定不依赖后续字符的强文本结束边界（EOF、空白、逗号/分号、中文句读）。
// 不包含 '.'、':'、'?'、'!'（可能与后续明文构成 :CANARY/?CANARY/!CANARY/.CANARY 拼接）以及任何闭合括号。
func isHardProseTerminator(text string, pos int) bool {
	if pos >= len(text) {
		return true
	}
	b := text[pos]
	if isASCIIWhitespace(b) || b == ',' || b == ';' {
		return true
	}
	if b >= utf8.RuneSelf {
		r, _ := utf8.DecodeRuneInString(text[pos:])
		return isCJKSentencePunctuation(r)
	}
	return false
}

// isValidCompoundProseEnd 单向校验合法文本结束序列：允许零或多个闭合括号（处理嵌套 JSON `}}` / `]}` 与括号包裹 `(...).`），
// 若位于已开启的 Markdown 行内代码段内且紧接等长闭合反引号，则消耗该闭合定界符并继续校验其后的普通文本边界；
// 最终必须落于强文本结束边界或仅跟强结束边界的句末标点（'.' / ':' / '!' / '?'）；
// 若刚刚闭合中文括号（如 `（Authorization: Token ${TOKEN}）然后继续。`），也允许直接衔接中文正文，绝不放行 ASCII 凭据拼接。
func isValidCompoundProseEnd(text string, pos, openBackticks int, afterCJKClose bool) (int, bool) {
	p := pos
	sawCJKClose := afterCJKClose
	for p < len(text) {
		b := text[p]
		if b == ')' || b == ']' || b == '}' {
			p++
			continue
		}
		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(text[p:])
			if isCJKClosingBracket(r) {
				sawCJKClose = true
				p += size
				continue
			}
		}
		break
	}
	if p < len(text) && text[p] == '`' && openBackticks > 0 && backtickRunLen(text, p) == openBackticks {
		return isValidCompoundProseEnd(text, p+openBackticks, 0, false)
	}
	if isHardProseTerminator(text, p) {
		return p, true
	}
	b := text[p]
	if b == '.' || b == ':' || b == '!' || b == '?' {
		if isHardProseTerminator(text, p+1) {
			return p + 1, true
		}
		return pos, false
	}
	if sawCJKClose && b >= utf8.RuneSelf {
		r, _ := utf8.DecodeRuneInString(text[p:])
		if isCJKHanOrSentence(r) {
			return p, true
		}
	}
	return pos, false
}

// isQuotedHeaderEndBoundary 校验带引号 Header 闭合引号后的合法边界：
// - 结构化模式与空值引号（allowShellPipe=false）严禁放行 Shell 管道/连接符（拦截 SQL `||` 与公式 `&` 拼接）与 Markdown 反引号；
// - 文本模式完整占位符（allowShellPipe=true）支持真实 Shell 管道/命令连接符、等长 Markdown 闭合反引号、嵌套 JSON 与中文句读。
func isQuotedHeaderEndBoundary(text string, pos, openBackticks int, strictStructured, allowShellPipe bool) (int, bool) {
	if pos >= len(text) {
		return pos, true
	}
	b := text[pos]
	if isASCIIWhitespace(b) {
		return pos, true
	}
	if b == ',' {
		return pos, true
	}
	if b == ';' {
		if pos+1 >= len(text) || isASCIIWhitespace(text[pos+1]) {
			return pos, true
		}
		return pos, false
	}
	if strictStructured {
		return pos, false
	}
	if allowShellPipe {
		// 仅放行真实 Shell 管道与命令连接符：单 '|' 后不接引号（拒绝 |'x' / ||'x'），'||' 与 '&&' 后须跟空白且不接引号字面量，单 '&' 后须跟空白或 EOF（拒绝 &"x"）。
		if b == '|' {
			if pos+1 < len(text) && text[pos+1] == '|' {
				if pos+2 < len(text) && isASCIIWhitespace(text[pos+2]) {
					afterWS := skipHorizontalSpace(text, pos+2)
					if afterWS < len(text) && (text[afterWS] == '\'' || text[afterWS] == '"') {
						return pos, false
					}
					return pos, true
				}
				return pos, false
			}
			if pos+1 >= len(text) || (text[pos+1] != '\'' && text[pos+1] != '"') {
				return pos, true
			}
			return pos, false
		}
		if b == '&' {
			if pos+1 < len(text) && text[pos+1] == '&' {
				if pos+2 < len(text) && isASCIIWhitespace(text[pos+2]) {
					afterWS := skipHorizontalSpace(text, pos+2)
					if afterWS < len(text) && (text[afterWS] == '\'' || text[afterWS] == '"') {
						return pos, false
					}
					return pos, true
				}
				return pos, false
			}
			if pos+1 >= len(text) || isASCIIWhitespace(text[pos+1]) {
				afterWS := skipHorizontalSpace(text, pos+1)
				if afterWS < len(text) && (text[afterWS] == '\'' || text[afterWS] == '"') {
					return pos, false
				}
				return pos, true
			}
			return pos, false
		}
	}
	if b == '`' {
		if openBackticks == 0 || backtickRunLen(text, pos) != openBackticks {
			return pos, false
		}
		return isValidCompoundProseEnd(text, pos+openBackticks, 0, false)
	}
	return isValidCompoundProseEnd(text, pos, openBackticks, false)
}

func isPlaceholderBoundary(text string, pos, openBackticks int) bool {
	if pos >= len(text) {
		return true
	}
	b := text[pos]
	if b == '"' || b == '\'' {
		_, ok := isQuotedHeaderEndBoundary(text, pos+1, openBackticks, false, true)
		return ok
	}
	if b == '`' {
		if openBackticks == 0 || backtickRunLen(text, pos) != openBackticks {
			return false
		}
		_, ok := isValidCompoundProseEnd(text, pos+openBackticks, 0, false)
		return ok
	}
	_, ok := isValidCompoundProseEnd(text, pos, openBackticks, false)
	return ok
}

// matchCompletePlaceholderAt 从 text[pos:] 起始位置线性匹配完整的结构化占位符（${VAR}、{{VAR}} 或 <Label>），
// 不设 258 字节截断窗口也不人为限制环境变量/模板变量名长度；匹配后直接核验真实原文中的后续边界字符。
func matchCompletePlaceholderAt(text string, pos, openBackticks int) (int, bool) {
	if pos >= len(text) {
		return pos, false
	}
	var end int
	switch {
	case strings.HasPrefix(text[pos:], "${"):
		p := pos + 2
		if p >= len(text) || !isPlaceholderIdentStart(text[p]) {
			return pos, false
		}
		p++
		for p < len(text) && isPlaceholderIdentChar(text[p]) {
			p++
		}
		if p >= len(text) || text[p] != '}' {
			return pos, false
		}
		end = p + 1
	case strings.HasPrefix(text[pos:], "{{"):
		p := pos + 2
		for p < len(text) && (text[p] == ' ' || text[p] == '\t') {
			p++
		}
		if p >= len(text) || !isPlaceholderIdentStart(text[p]) {
			return pos, false
		}
		p++
		for p < len(text) && isPlaceholderIdentChar(text[p]) {
			p++
		}
		for p < len(text) && (text[p] == ' ' || text[p] == '\t') {
			p++
		}
		if p+1 >= len(text) || text[p] != '}' || text[p+1] != '}' {
			return pos, false
		}
		end = p + 2
	case text[pos] == '<':
		// placeholderAngleRe 最长合法长度为 258 字节；仅在最多 258 字节内寻找闭合 '>'，再直接对照真实原文 text[end] 判断边界。
		limit := min(len(text), pos+258)
		rel := strings.IndexByte(text[pos:limit], '>')
		if rel <= 1 {
			return pos, false
		}
		cand := text[pos : pos+rel+1]
		if !placeholderAngleRe.MatchString(cand) || strings.TrimSpace(cand[1:len(cand)-1]) == "" {
			return pos, false
		}
		end = pos + rel + 1
	default:
		return pos, false
	}
	if !isPlaceholderBoundary(text, end, openBackticks) {
		return pos, false
	}
	return end, true
}

func isPlaceholderIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isPlaceholderIdentChar(b byte) bool {
	return isPlaceholderIdentStart(b) || (b >= '0' && b <= '9') || b == '.' || b == '-'
}

func skipHorizontalSpace(text string, pos int) int {
	for pos < len(text) && (text[pos] == ' ' || text[pos] == '\t') {
		pos++
	}
	return pos
}

func skipAllWhitespace(text string, pos int) int {
	for pos < len(text) && (text[pos] == ' ' || text[pos] == '\t' || text[pos] == '\r' || text[pos] == '\n') {
		pos++
	}
	return pos
}

func containsAuthHeaderCredential(text string, strictStructured bool) bool {
	var codeTracker codeSpanTracker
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
		if end >= len(text) {
			continue
		}
		openBackticks := 0
		if !strictStructured {
			openBackticks = codeTracker.advanceTo(text, start)
		}
		hasNewline := strings.ContainsAny(text[start:end], "\r\n")
		openQuote := headerOpeningQuote(text, start, end, openBackticks)

		if openQuote != 0 {
			if openQuote == '`' {
				if strictStructured || hasNewline || openBackticks == 0 {
					return true
				}
				if backtickRunLen(text, end) == openBackticks {
					nextOff, ok := isValidCompoundProseEnd(text, end+openBackticks, 0, false)
					if !ok {
						return true
					}
					offset = nextOff
					continue
				}
				phEnd, ok := matchCompletePlaceholderAt(text, end, openBackticks)
				if !ok {
					return true
				}
				p := skipHorizontalSpace(text, phEnd)
				if backtickRunLen(text, p) != openBackticks {
					return true
				}
				nextOff, ok := isValidCompoundProseEnd(text, p+openBackticks, 0, false)
				if !ok {
					return true
				}
				offset = nextOff
				continue
			}
			// 外层或方案前已有单/双引号：空值严禁放行 Shell 管道/连接符（防 SQL `||` 与公式 `&` 拼接）。
			if text[end] == openQuote {
				nextOff, ok := isQuotedHeaderEndBoundary(text, end+1, openBackticks, strictStructured, false)
				if hasNewline || !ok {
					return true
				}
				offset = nextOff
				continue
			}
			if strictStructured || hasNewline {
				return true
			}
			phEnd, ok := matchCompletePlaceholderAt(text, end, openBackticks)
			if !ok {
				return true
			}
			p := skipHorizontalSpace(text, phEnd)
			if p >= len(text) || text[p] != openQuote {
				return true
			}
			nextOff, ok := isQuotedHeaderEndBoundary(text, p+1, openBackticks, false, true)
			if !ok {
				return true
			}
			offset = nextOff
			continue
		}

		// 无外层引号但候选值本身以单/双引号起始（如 Authorization: Token "\n  CANARY" 或 Authorization: Bearer "<JWT Token>"）。
		if text[end] == '"' || text[end] == '\'' {
			q := text[end]
			p := skipHorizontalSpace(text, end+1)
			if p < len(text) && text[p] == q {
				nextOff, ok := isQuotedHeaderEndBoundary(text, p+1, openBackticks, strictStructured, false)
				if hasNewline || !ok {
					return true
				}
				offset = nextOff
				continue
			}
			// 跨行引号值：若引号内换行后存在任何非闭合引号字符（如 "\n  CANARY987654"），一律在文本与结构化模式中拦截。
			if p < len(text) && (text[p] == '\r' || text[p] == '\n') {
				nextNonWS := skipAllWhitespace(text, p)
				if nextNonWS < len(text) && text[nextNonWS] == q {
					nextOff, ok := isQuotedHeaderEndBoundary(text, nextNonWS+1, openBackticks, strictStructured, false)
					if !ok {
						return true
					}
					offset = nextOff
					continue
				}
				return true
			}
			if strictStructured || hasNewline {
				return true
			}
			phEnd, ok := matchCompletePlaceholderAt(text, p, openBackticks)
			if !ok {
				return true
			}
			closePos := skipHorizontalSpace(text, phEnd)
			if closePos >= len(text) || text[closePos] != q {
				return true
			}
			nextOff, ok := isQuotedHeaderEndBoundary(text, closePos+1, openBackticks, false, true)
			if !ok {
				return true
			}
			offset = nextOff
			continue
		}

		// 无引号独立认证值：由于前缀以贪婪 \s+ 结尾，text[end] 必然是非空白字符。
		if strictStructured || hasNewline {
			return true
		}
		phEnd, ok := matchCompletePlaceholderAt(text, end, openBackticks)
		if !ok {
			return true
		}
		p := skipHorizontalSpace(text, phEnd)
		if p < len(text) {
			if isHardProseTerminator(text, p) {
				offset = p
				continue
			}
			if text[p] == '`' {
				if openBackticks == 0 || backtickRunLen(text, p) != openBackticks {
					return true
				}
				nextOff, ok := isValidCompoundProseEnd(text, p+openBackticks, 0, false)
				if !ok {
					return true
				}
				offset = nextOff
				continue
			}
			if text[p] == '.' || text[p] == ':' || text[p] == '!' || text[p] == '?' {
				if !isHardProseTerminator(text, p+1) {
					return true
				}
				offset = p + 1
				continue
			}
			// 无引号 Header 的 ASCII/中文右括号必须与 Authorization 前紧邻的左括号严格配对，且其后满足合法组合结束边界。
			closeRune, closeSize := utf8.DecodeRuneInString(text[p:])
			wantOpen := matchingOpenRune(closeRune)
			if wantOpen == 0 {
				return true
			}
			prevRune, _ := utf8.DecodeLastRuneInString(text[:start])
			if start == 0 || prevRune != wantOpen {
				return true
			}
			nextOff, ok := isValidCompoundProseEnd(text, p+closeSize, openBackticks, isCJKClosingBracket(closeRune))
			if !ok {
				return true
			}
			offset = nextOff
			continue
		}
		offset = p
	}
	return false
}

func headerOpeningQuote(text string, start, end, openBackticks int) byte {
	prefix := text[start:end]
	if sep := strings.IndexAny(prefix, ":="); sep >= 0 {
		afterSep := strings.TrimLeft(prefix[sep+1:], " \t\r\n")
		if len(afterSep) > 0 && (afterSep[0] == '"' || afterSep[0] == '\'') {
			return afterSep[0]
		}
	}
	if start > 0 {
		switch text[start-1] {
		case '"', '\'':
			return text[start-1]
		case '`':
			if openBackticks > 0 && start >= openBackticks && backtickRunLen(text, start-openBackticks) == openBackticks {
				return '`'
			}
		}
	}
	return 0
}

func containsBearerCredential(text string, strictStructured bool) bool {
	var codeTracker codeSpanTracker
	for offset := 0; offset < len(text); {
		loc := secretBearerPrefixRe.FindStringIndex(text[offset:])
		if loc == nil {
			break
		}
		start, end := offset+loc[0], offset+loc[1]
		offset = end
		// 正则使用切片 text[offset:] 搜索时，显式核验 start 之前不是 ASCII 单词字符，保持完整字符串上的 \b 语义一致。
		if start > 0 && isASCIIWordChar(text[start-1]) {
			continue
		}
		if end >= len(text) {
			continue
		}
		openBackticks := 0
		if !strictStructured {
			openBackticks = codeTracker.advanceTo(text, start)
		}
		hasNewline := strings.ContainsAny(text[start:end], "\r\n")

		// 1) 代码字符串字面量拼接（仅当配对起始引号或等长开启反引号紧贴 "Bearer" 之前，且闭合后为合法边界）不视作凭据。
		if !strictStructured && !hasNewline {
			if (text[end] == '\'' || text[end] == '"') && start > 0 && text[start-1] == text[end] {
				if nextOff, ok := isQuotedHeaderEndBoundary(text, end+1, openBackticks, false, false); ok {
					offset = nextOff
					continue
				}
			}
			if text[end] == '`' && openBackticks > 0 && start >= openBackticks &&
				backtickRunLen(text, start-openBackticks) == openBackticks &&
				backtickRunLen(text, end) == openBackticks {
				if nextOff, ok := isValidCompoundProseEnd(text, end+openBackticks, 0, false); ok {
					offset = nextOff
					continue
				}
			}
		}

		// 2) 非严格、同一行场景允许完整的结构化占位符（${VAR}、{{VAR}}、<Label>），且直接核验原文后续边界。
		if !strictStructured && !hasNewline {
			if phEnd, ok := matchCompletePlaceholderAt(text, end, openBackticks); ok {
				offset = phEnd
				continue
			}
		}

		// 3) 候选值以单/双引号或反引号起始：非严格同一行仅放行包裹完整占位符的反引号（如 Use Bearer `<JWT Token>`）或空引号，
		// 其余非空明文（如 Bearer "+CANARY"、Use Bearer `CANARY987654`、Use ``Bearer ` CANARY ` ``）一律拦截。
		if text[end] == '\'' || text[end] == '"' {
			q := text[end]
			p := skipHorizontalSpace(text, end+1)
			if !strictStructured && !hasNewline && p < len(text) && text[p] == q {
				if nextOff, ok := isQuotedHeaderEndBoundary(text, p+1, openBackticks, false, false); ok {
					offset = nextOff
					continue
				}
			}
			return true
		}
		if text[end] == '`' {
			if strictStructured || hasNewline || openBackticks > 0 {
				return true
			}
			tickLen := backtickRunLen(text, end)
			p := skipHorizontalSpace(text, end+tickLen)
			phEnd, ok := matchCompletePlaceholderAt(text, p, tickLen)
			if !ok {
				return true
			}
			closePos := skipHorizontalSpace(text, phEnd)
			if backtickRunLen(text, closePos) != tickLen {
				return true
			}
			nextOff, ok := isValidCompoundProseEnd(text, closePos+tickLen, 0, false)
			if !ok {
				return true
			}
			offset = nextOff
			continue
		}

		// 4) 其他非空白起始字符：结构化模式与跨行模式直接拒绝；自然语言模式仅放行严格限定的同一行认证术语词。
		if strictStructured || hasNewline {
			return true
		}
		tokEnd := end
		for tokEnd < len(text) {
			switch text[tokEnd] {
			case ' ', '\t', '\r', '\n', '"', '\'', '`', ',', ';':
				goto tokDone
			}
			tokEnd++
			// 自然语言豁免词最长不超过 20 字符；超出即可直接判定非自然语言豁免并拒绝，避免无界回扫。
			if tokEnd-end > 20 {
				return true
			}
		}
	tokDone:
		tok := text[end:tokEnd]
		if tok == "" {
			// 此时 text[end] 只能是 ',' 或 ';'（空格/换行已被 \s+ 消耗，引号与反引号已在分支 3 拦截）。
			continue
		}
		if isBearerProseContext(text, start, tok) {
			offset = tokEnd
			continue
		}
		return true
	}
	return false
}

func isASCIIWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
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

func sameAsSiblingDotGit(parentRoot *os.Root, info os.FileInfo) (bool, error) {
	if parentRoot == nil || info == nil {
		return false, nil
	}
	dotGitInfo, err := parentRoot.Lstat(".git")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(info, dotGitInfo), nil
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
	if rejectDotGit {
		isDotGit, gErr := sameAsSiblingDotGit(cur, info)
		if gErr != nil {
			return nil, "", gErr
		}
		if isDotGit {
			return nil, "", fmt.Errorf("unsafe output directory")
		}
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
