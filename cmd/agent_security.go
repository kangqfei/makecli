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
	"sort"
	"strings"
	"unicode"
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

type codeSpan struct {
	openStart  int
	openEnd    int
	closeStart int
}

func (s codeSpan) valid() bool {
	return s.openEnd > s.openStart
}

func (s codeSpan) closeEnd() int {
	return s.closeStart + (s.openEnd - s.openStart)
}

const smallBacktickRunLimit = 16

type fenceState struct {
	char       byte // '`' 或 '~'，0 表示当前不处于围栏代码块内
	length     int  // >= 3
	baseIndent int  // 所属 Markdown 列表容器的内容列起点（顶层为 0）
}

type listIndentStack struct {
	inline   [8]int
	overflow []int
	depth    int
}

func (s *listIndentStack) at(i int) int {
	if i < len(s.inline) {
		return s.inline[i]
	}
	return s.overflow[i-len(s.inline)]
}

func (s *listIndentStack) top() int {
	if s.depth == 0 {
		return 0
	}
	return s.at(s.depth - 1)
}

func (s *listIndentStack) popAbove(indent int) {
	for s.depth > 0 && indent < s.at(s.depth-1) {
		s.depth--
	}
	if s.depth <= len(s.inline) {
		s.overflow = s.overflow[:0]
	} else {
		s.overflow = s.overflow[:s.depth-len(s.inline)]
	}
}

func (s *listIndentStack) push(col int) {
	if s.depth > 0 && s.at(s.depth-1) == col {
		return
	}
	if s.depth < len(s.inline) {
		s.inline[s.depth] = col
	} else {
		idx := s.depth - len(s.inline)
		if idx < len(s.overflow) {
			s.overflow[idx] = col
		} else {
			s.overflow = append(s.overflow, col)
		}
	}
	s.depth++
}

// matchesOpeningFence 在顶层或当前活跃列表容器栈中按 O(log d) 二分定位最近父容器，检查 [lineStart, lineEnd) 是否开启合法围栏。
func (s *listIndentStack) matchesOpeningFence(text string, lineStart, lineEnd int) bool {
	if _, _, ok := parseOpeningFenceLineAt(text, lineStart, lineEnd, 3); ok {
		return true
	}
	if s.depth == 0 {
		return false
	}
	p := lineStart
	for p < lineEnd && text[p] == ' ' {
		p++
	}
	indent := p - lineStart
	lo, hi := 0, s.depth
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if s.at(mid) <= indent {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return false
	}
	base := s.at(lo - 1)
	if indent <= base+3 {
		if _, _, ok := parseOpeningFenceLineAt(text, lineStart+base, lineEnd, 3); ok {
			return true
		}
	}
	return false
}

type fenceTracker struct {
	pos   int
	state fenceState
	lists listIndentStack
}

func findLineEnd(text string, pos int) int {
	for pos < len(text) && text[pos] != '\n' && text[pos] != '\r' {
		pos++
	}
	return pos
}

func findLineStart(text string, pos int) int {
	for pos > 0 && text[pos-1] != '\n' && text[pos-1] != '\r' {
		pos--
	}
	return pos
}

// parseFenceRunFrom 从指定列起点 start 起按 CommonMark §4.5 解析围栏前缀：至多 maxIndent 个前导空格，后接 3 个及以上连续 '`' 或 '~'。
func parseFenceRunFrom(text string, start, lineEnd, maxIndent int) (ch byte, count int, afterRun int, ok bool) {
	p := start
	for p < lineEnd && text[p] == ' ' && p-start < maxIndent {
		p++
	}
	if p >= lineEnd || (text[p] != '`' && text[p] != '~') {
		return 0, 0, p, false
	}
	ch = text[p]
	runStart := p
	for p < lineEnd && text[p] == ch {
		p++
	}
	count = p - runStart
	if count < 3 {
		return 0, 0, p, false
	}
	return ch, count, p, true
}

// parseOpeningFenceLineAt 判断从 start 起至 lineEnd 是否为合法 CommonMark §4.5 开启围栏（反引号围栏信息串不得含反引号）。
func parseOpeningFenceLineAt(text string, start, lineEnd, maxIndent int) (byte, int, bool) {
	ch, count, afterRun, ok := parseFenceRunFrom(text, start, lineEnd, maxIndent)
	if !ok {
		return 0, 0, false
	}
	if ch == '`' && strings.IndexByte(text[afterRun:lineEnd], '`') >= 0 {
		return 0, 0, false
	}
	return ch, count, true
}

// parseListMarker 解析 CommonMark §5.2 列表项标记（- / + / * 或 1..9 位数字接 . / )），返回该列表项的内容列起点。
func parseListMarker(text string, lineStart, markerPos, lineEnd int) (contentCol int, ok bool) {
	if markerPos >= lineEnd {
		return 0, false
	}
	mEnd := markerPos
	switch text[markerPos] {
	case '-', '+', '*':
		mEnd = markerPos + 1
	default:
		digits := 0
		for mEnd < lineEnd && text[mEnd] >= '0' && text[mEnd] <= '9' && digits < 9 {
			mEnd++
			digits++
		}
		if digits == 0 || mEnd >= lineEnd || (text[mEnd] != '.' && text[mEnd] != ')') {
			return 0, false
		}
		mEnd++
	}
	if mEnd < lineEnd && text[mEnd] != ' ' && text[mEnd] != '\t' {
		return 0, false
	}
	after := mEnd
	for after < lineEnd && text[after] == ' ' {
		after++
	}
	ws := after - mEnd
	if after == lineEnd || ws == 0 || ws > 4 {
		return (mEnd - lineStart) + 1, true
	}
	return after - lineStart, true
}

// isClosingFenceLine 判断单行 [lineStart, lineEnd) 是否闭合给定开启围栏 open（字符一致、长度 >= 开启围栏、缩进不超过容器起点 + 3、无尾随非空白）。
func isClosingFenceLine(text string, lineStart, lineEnd int, open fenceState) bool {
	if open.char == 0 {
		return false
	}
	ch, count, afterRun, ok := parseFenceRunFrom(text, lineStart, lineEnd, open.baseIndent+3)
	if !ok || ch != open.char || count < open.length {
		return false
	}
	p := afterRun
	for p < lineEnd && (text[p] == ' ' || text[p] == '\t') {
		p++
	}
	return p == lineEnd
}

// isClosingFenceAt 直接从 lineStart 流式检查是否闭合给定围栏 open，无需先调用 findLineEnd 扫整行，
// 同时返回实际扫描字节数供 skipExprWhitespaceCached 计入缓存成本。
func isClosingFenceAt(text string, lineStart int, open fenceState) (matched bool, scanned int) {
	if open.char == 0 {
		return false, 0
	}
	p := lineStart
	maxSpaces := open.baseIndent + 3
	spaces := 0
	for p < len(text) && text[p] == ' ' && spaces <= maxSpaces {
		p++
		spaces++
	}
	if spaces > maxSpaces || p >= len(text) || text[p] != open.char {
		return false, p - lineStart
	}
	runStart := p
	for p < len(text) && text[p] == open.char {
		p++
	}
	if p-runStart < open.length {
		return false, p - lineStart
	}
	for p < len(text) && (text[p] == ' ' || text[p] == '\t') {
		p++
	}
	matched = p >= len(text) || text[p] == '\r' || text[p] == '\n'
	return matched, p - lineStart
}

func advancePastNewline(text string, le int) int {
	if le >= len(text) {
		return le
	}
	if text[le] == '\r' && le+1 < len(text) && text[le+1] == '\n' {
		return le + 2
	}
	return le + 1
}

func (f *fenceTracker) processLine(text string, ls, le int) {
	if f.state.char != 0 {
		if isClosingFenceLine(text, ls, le, f.state) {
			f.state = fenceState{}
		}
		return
	}
	p := ls
	for p < le && text[p] == ' ' {
		p++
	}
	if p >= le {
		return
	}
	indent := p - ls
	f.lists.popAbove(indent)
	curBase := f.lists.top()
	if indent > curBase+3 {
		return
	}
	if contentCol, isList := parseListMarker(text, ls, p, le); isList {
		f.lists.push(contentCol)
		// 支持单层与任意深度嵌套列表标记后直接同行开启围栏（CommonMark Examples 318 & 324）。
		if ch, n, ok := parseOpeningFenceLineAt(text, ls+contentCol, le, 3); ok {
			f.state = fenceState{char: ch, length: n, baseIndent: contentCol}
		}
		return
	}
	base := 0
	if curBase > 0 && indent >= curBase {
		base = curBase
	}
	// 支持顶层围栏及任意深度列表容器内缩进围栏（CommonMark Example 263），同时继续拒绝顶层 4+ 空格伪围栏。
	if ch, n, ok := parseOpeningFenceLineAt(text, ls+base, le, 3); ok {
		f.state = fenceState{char: ch, length: n, baseIndent: base}
	}
}

// advanceToLine 单向推进至 [lineStart, lineEnd) 所在行：
// 返回本行起始时的围栏状态 openFence，并单次处理当前行以更新 f.lists 供跨行前瞻使用；每个物理行全程至多扫描一次，严格 O(N)。
func (f *fenceTracker) advanceToLine(text string, lineStart, lineEnd int) fenceState {
	for f.pos < lineStart {
		ls := f.pos
		le := findLineEnd(text, ls)
		f.processLine(text, ls, le)
		f.pos = advancePastNewline(text, le)
	}
	openAtLineStart := f.state
	if f.pos == lineStart {
		f.processLine(text, lineStart, lineEnd)
		f.pos = advancePastNewline(text, lineEnd)
	}
	return openAtLineStart
}

type triviaJumpKey struct {
	pos               int
	openFence         fenceState
	allowNewlineHash  bool
	allowBareDashDash bool
	onNewLine         bool
}

type triviaJumpVal struct {
	next           int
	crossedNL      bool
	crossedFence   bool
	sawComment     bool
	endedWithSpace bool
}

type wsJumpKey struct {
	pos       int
	openFence fenceState
}

type wsJumpVal struct {
	next         int
	crossedNL    bool
	crossedFence bool
}

type exprPrefixKind uint8

const (
	exprPrefixQuotedLiteral exprPrefixKind = iota
	exprPrefixCodeVar
)

type exprPrefixKey struct {
	pos       int
	openFence fenceState
	allowHash bool
	onNewLine bool
	kind      exprPrefixKind
}

type closeBracketEndVal struct {
	end    int
	sawCJK bool
}

type lineSpanCache struct {
	lineStart            int
	lineEnd              int
	loaded               bool
	hasTicks             bool
	lastSmall            [smallBacktickRunLimit + 1]int
	lastLarge            map[int]int
	scanPos              int
	bsCount              int
	curSpan              codeSpan
	hasSpan              bool
	fences               fenceTracker
	openFence            fenceState
	blockCloseInit       bool
	blockCloseSearchFrom int
	nextBlockClosePos    int
	blockCloseWork       int
	allBlockClosesBuilt  bool
	allBlockCloses       []int
	curLineTermInit      bool
	curLineTermFrom      int
	curLineTermPos       int
	lineTermInit         bool
	lineTermSearchFrom   int
	nextLineTermPos      int
	noLineTermFrom       int
	noLineTermTo         int
	lineTermWork         int
	allLineTermsBuilt    bool
	allLineTerms         []int
	fenceCloseInit       bool
	fenceCloseState      fenceState
	fenceCloseSearchFrom int
	nextFenceClosePos    int
	wsJumps              map[wsJumpKey]wsJumpVal
	triviaJumps          map[triviaJumpKey]triviaJumpVal
	exprMemo             map[exprPrefixKey]bool
	exprSteps            int
	closeBracketEnd      map[int]closeBracketEndVal
}

// spanContaining 按 CommonMark §6.1 规则流式定位包含 pos 的已确认配对行内代码段：
// - Pass 1 单遍记录每种原始反引号游程长度在本行最后出现位置（长度 <=16 使用栈上固定数组，>16 仅按不同长度记录）；
// - Pass 2 流式仅维护单个活跃 codeSpan，未配对反引号按 CommonMark Example 349 在 O(1) 跳过，代码段内反斜杠按字面量处理；
// - 总体严格 O(N) 时间、近 O(1) 辅助内存（避免构建完整游程/代码段数组导致的高内存放大）。
func (c *lineSpanCache) spanContaining(text string, pos int) codeSpan {
	c.advancePastClose(text, pos)
	if c.hasSpan && c.curSpan.openEnd <= pos && pos < c.curSpan.closeStart {
		return c.curSpan
	}
	return codeSpan{}
}

// spanStartingAt O(1) 定位起点恰好为 pos 的已确认配对行内代码段（支持任意长度反引号定界符）。
func (c *lineSpanCache) spanStartingAt(text string, pos int) codeSpan {
	if pos >= len(text) {
		return codeSpan{}
	}
	c.advancePastClose(text, pos)
	if c.hasSpan && c.curSpan.openStart == pos {
		return c.curSpan
	}
	return codeSpan{}
}

func (c *lineSpanCache) advancePastClose(text string, pos int) {
	if !c.loaded || pos < c.lineStart || pos >= c.lineEnd {
		c.loadLine(text, pos)
	}
	if !c.hasTicks {
		return
	}
	for (!c.hasSpan || c.curSpan.closeStart <= pos) && c.scanPos < c.lineEnd {
		if !c.nextSpan(text) {
			break
		}
	}
	if c.hasSpan && c.curSpan.closeStart <= pos {
		c.hasSpan = false
	}
}

func (c *lineSpanCache) loadLine(text string, pos int) {
	ls := pos
	for ls > 0 && text[ls-1] != '\n' && text[ls-1] != '\r' {
		ls--
	}
	le := pos
	for le < len(text) && text[le] != '\n' && text[le] != '\r' {
		le++
	}
	c.lineStart = ls
	c.lineEnd = le
	c.loaded = true
	c.curLineTermInit = false
	c.openFence = c.fences.advanceToLine(text, ls, le)
	c.scanPos = ls
	c.bsCount = 0
	c.hasSpan = false
	c.curSpan = codeSpan{}
	c.hasTicks = false
	// 换行时释放 lastLarge 引用而非 clear(map)，避免早期巨型长行保留的大容量表拖累后续短行的清空成本。
	c.lastLarge = nil
	if strings.IndexByte(text[ls:le], '`') < 0 {
		return
	}
	c.hasTicks = true
	for i := range c.lastSmall {
		c.lastSmall[i] = -1
	}
	// Pass 1：单遍记录本行每种原始反引号游程长度最后一次出现的起始位置。
	for i := ls; i < le; {
		if text[i] != '`' {
			i++
			continue
		}
		start := i
		for i < le && text[i] == '`' {
			i++
		}
		runLen := i - start
		if runLen <= smallBacktickRunLimit {
			c.lastSmall[runLen] = start
		} else {
			if c.lastLarge == nil {
				c.lastLarge = make(map[int]int)
			}
			c.lastLarge[runLen] = start
		}
	}
}

func (c *lineSpanCache) lastRawRunPos(runLen int) int {
	if runLen <= smallBacktickRunLimit {
		return c.lastSmall[runLen]
	}
	if p, ok := c.lastLarge[runLen]; ok {
		return p
	}
	return -1
}

func (c *lineSpanCache) nextSpan(text string) bool {
	c.hasSpan = false
	for c.scanPos < c.lineEnd {
		switch text[c.scanPos] {
		case '\\':
			c.bsCount++
			c.scanPos++
		case '`':
			escapedFirst := c.bsCount%2 == 1
			c.bsCount = 0
			runStart := c.scanPos
			for c.scanPos < c.lineEnd && text[c.scanPos] == '`' {
				c.scanPos++
			}
			openStart := runStart
			k := c.scanPos - runStart
			if escapedFirst {
				// 代码段外奇数个反斜杠仅转义游程中的第一个反引号。
				if k == 1 {
					continue
				}
				openStart++
				k--
			}
			openEnd := openStart + k
			if c.lastRawRunPos(k) < openEnd {
				// 未配对的反引号游程按 CommonMark 规范作为普通文本跳过，不影响后续合法代码段。
				continue
			}
			// 必然存在原始长度等于 k 的闭合游程（代码段内反斜杠按字面量处理）。
			for p := openEnd; p < c.lineEnd; {
				if text[p] != '`' {
					p++
					continue
				}
				closeStart := p
				for p < c.lineEnd && text[p] == '`' {
					p++
				}
				if p-closeStart == k {
					c.curSpan = codeSpan{
						openStart:  openStart,
						openEnd:    openEnd,
						closeStart: closeStart,
					}
					c.hasSpan = true
					c.scanPos = p
					c.bsCount = 0
					return true
				}
			}
			c.scanPos = c.lineEnd
			return false
		default:
			c.bsCount = 0
			c.scanPos++
		}
	}
	return false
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
// 若位于已确认的 Markdown 行内代码段内且位置正好抵达该代码段的真实闭合位置 span.closeStart，则消耗闭合定界符并继续校验其后边界；
// 最终必须落于强文本结束边界或仅跟强结束边界的句末标点（'.' / ':' / '!' / '?'）；
// 若刚刚闭合中文括号（如 `（Authorization: Token ${TOKEN}）然后继续。`），也允许直接衔接中文正文，绝不放行 ASCII 凭据拼接。
func isValidCompoundProseEnd(text string, pos int, span codeSpan, afterCJKClose bool) (int, bool) {
	return isValidCompoundProseEndCached(text, pos, span, afterCJKClose, nil)
}

func isValidCompoundProseEndCached(text string, pos int, span codeSpan, afterCJKClose bool, cache *lineSpanCache) (int, bool) {
	var p int
	sawCJKClose := afterCJKClose
	if !span.valid() && cache != nil && cache.closeBracketEnd != nil {
		if hit, ok := cache.closeBracketEnd[pos]; ok {
			p = hit.end
			sawCJKClose = sawCJKClose || hit.sawCJK
		} else {
			var runCJK bool
			p, runCJK = skipClosingBrackets(text, pos)
			if p-pos >= 16 {
				cache.closeBracketEnd[pos] = closeBracketEndVal{end: p, sawCJK: runCJK}
			}
			sawCJKClose = sawCJKClose || runCJK
		}
	} else {
		var runCJK bool
		p, runCJK = skipClosingBrackets(text, pos)
		if !span.valid() && cache != nil && p-pos >= 16 {
			if cache.closeBracketEnd == nil {
				cache.closeBracketEnd = make(map[int]closeBracketEndVal)
			}
			cache.closeBracketEnd[pos] = closeBracketEndVal{end: p, sawCJK: runCJK}
		}
		sawCJKClose = sawCJKClose || runCJK
	}
	if span.valid() && p == span.closeStart {
		return isValidCompoundProseEndCached(text, span.closeEnd(), codeSpan{}, false, cache)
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

func skipClosingBrackets(text string, pos int) (end int, sawCJK bool) {
	p := pos
	for p < len(text) {
		b := text[p]
		if b == ')' || b == ']' || b == '}' {
			p++
			continue
		}
		if b >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(text[p:])
			if isCJKClosingBracket(r) {
				sawCJK = true
				p += size
				continue
			}
		}
		break
	}
	return p, sawCJK
}

func isQuoteOrBacktick(b byte) bool {
	return b == '\'' || b == '"' || b == '`'
}

type quotedHeaderKind uint8

const (
	quotedHeaderEmpty       quotedHeaderKind = iota // "Authorization: Basic " / Authorization: Token ""
	quotedHeaderPlaceholder                         // "Authorization: Bearer ${TOKEN}"
	quotedHeaderBareBearer                          // 'Bearer ' / "Bearer " 代码字面量前缀
)

// nextExprWhitespaceRune 读取 pos 处的表达式空白符（含 ASCII 扩展空白 \v/\f 与 Unicode 空白如 U+00A0/U+2028/U+2029/U+3000/U+FEFF），
// 严格区分物理换行（\r/\n/\r\n，仅用于 CommonMark 围栏边界检测）与逻辑行终止符（含 U+2028/U+2029/U+0085，用于行注释终止）。
func nextExprWhitespaceRune(text string, pos int) (size int, isPhysicalNL bool, isLineTerm bool) {
	if pos >= len(text) {
		return 0, false, false
	}
	b := text[pos]
	switch b {
	case ' ', '\t', '\v', '\f':
		return 1, false, false
	case '\r':
		if pos+1 < len(text) && text[pos+1] == '\n' {
			return 2, true, true
		}
		return 1, true, true
	case '\n':
		return 1, true, true
	}
	if b < utf8.RuneSelf {
		return 0, false, false
	}
	r, sz := utf8.DecodeRuneInString(text[pos:])
	if unicode.IsSpace(r) || r == 0xFEFF {
		return sz, false, r == 0x2028 || r == 0x2029 || r == 0x0085
	}
	return 0, false, false
}

func isExprWhitespaceAt(text string, pos int) bool {
	sz, _, _ := nextExprWhitespaceRune(text, pos)
	return sz > 0
}

func buildAllLineTerms(text string) []int {
	var terms []int
	for p := 0; p < len(text); {
		b := text[p]
		if b == '\r' || b == '\n' {
			terms = append(terms, p)
			p++
			continue
		}
		if b < utf8.RuneSelf {
			p++
			continue
		}
		r, sz := utf8.DecodeRuneInString(text[p:])
		if r == 0x2028 || r == 0x2029 || r == 0x0085 {
			terms = append(terms, p)
		}
		p += sz
	}
	return terms
}

func buildAllBlockCloses(text string) []int {
	var closes []int
	for p := 0; p < len(text); {
		rel := strings.Index(text[p:], "*/")
		if rel < 0 {
			break
		}
		pos := p + rel
		closes = append(closes, pos)
		p = pos + 2
	}
	return closes
}

// findLineTerminatorBounded 在 [from, limit) 内定位首个逻辑行终止符（\r/\n/U+2028/U+2029/U+0085），未命中返回 limit。
// 常规文本走零分配快速缓存；当累计线性扫描量超过 len(text) 时一次性构建全量有序行终止符索引并切至 O(log N) 二分查询，
// 从根源消除相邻多个长块注释互相驱逐导致的二次扫描。
func findLineTerminatorBounded(text string, from, limit int, cache *lineSpanCache) int {
	if from >= limit {
		return limit
	}
	if cache != nil && cache.allLineTermsBuilt {
		idx := sort.SearchInts(cache.allLineTerms, from)
		if idx < len(cache.allLineTerms) && cache.allLineTerms[idx] < limit {
			return cache.allLineTerms[idx]
		}
		return limit
	}
	if cache != nil && cache.curLineTermInit && from >= cache.curLineTermFrom && from <= cache.curLineTermPos {
		if cache.curLineTermPos < limit {
			return cache.curLineTermPos
		}
		return limit
	}
	if cache != nil && cache.lineTermInit && from >= cache.lineTermSearchFrom && from <= cache.nextLineTermPos {
		if cache.nextLineTermPos < limit {
			return cache.nextLineTermPos
		}
		return limit
	}
	if cache != nil && cache.noLineTermTo > cache.noLineTermFrom && from >= cache.noLineTermFrom && limit <= cache.noLineTermTo {
		return limit
	}
	p := from
	for p < limit {
		b := text[p]
		if b == '\r' || b == '\n' {
			break
		}
		if b < utf8.RuneSelf {
			p++
			continue
		}
		r, sz := utf8.DecodeRuneInString(text[p:])
		if r == 0x2028 || r == 0x2029 || r == 0x0085 {
			break
		}
		p += sz
	}
	if cache != nil {
		cache.lineTermWork += p - from
		if cache.lineTermWork > len(text) {
			cache.allLineTerms = buildAllLineTerms(text)
			cache.allLineTermsBuilt = true
			return p
		}
		if p < limit || limit == len(text) {
			if cache.loaded && from >= cache.lineStart && from <= cache.lineEnd {
				if !cache.curLineTermInit || from > cache.curLineTermPos || (p-from) > (cache.curLineTermPos-cache.curLineTermFrom) {
					cache.curLineTermInit = true
					cache.curLineTermFrom = from
					cache.curLineTermPos = p
				}
			} else if !cache.lineTermInit || from > cache.nextLineTermPos || (p-from) > (cache.nextLineTermPos-cache.lineTermSearchFrom) {
				cache.lineTermInit = true
				cache.lineTermSearchFrom = from
				cache.nextLineTermPos = p
			}
		} else if from >= cache.noLineTermTo || (limit-from) > (cache.noLineTermTo-cache.noLineTermFrom) {
			cache.noLineTermFrom = from
			cache.noLineTermTo = limit
		}
	}
	return p
}

// skipToLineTerminator 跳过单行注释正文直到下一个逻辑行终止符（\r/\n/U+2028/U+2029/U+0085）或 EOF。
func skipToLineTerminator(text string, pos int, cache *lineSpanCache) int {
	return findLineTerminatorBounded(text, pos, len(text), cache)
}

// findBlockCommentClose 查找 text[from:] 中首个 "*/" 位置（无则返回 -1）。
// 常规文本走零分配单槽缓存；当累计扫描量超过 len(text) 时一次性构建全量有序闭合位置索引并切至 O(log N) 二分查询，
// 确保任意数量相邻或交错的长块注释总扫描量严格有界。
func findBlockCommentClose(text string, from int, cache *lineSpanCache) int {
	if from >= len(text) {
		return -1
	}
	if cache != nil && cache.allBlockClosesBuilt {
		idx := sort.SearchInts(cache.allBlockCloses, from)
		if idx < len(cache.allBlockCloses) {
			return cache.allBlockCloses[idx]
		}
		return -1
	}
	if cache != nil && cache.blockCloseInit && from >= cache.blockCloseSearchFrom {
		if cache.nextBlockClosePos < 0 || from <= cache.nextBlockClosePos {
			return cache.nextBlockClosePos
		}
	}
	rel := strings.Index(text[from:], "*/")
	pos := -1
	scanned := len(text) - from
	if rel >= 0 {
		pos = from + rel
		scanned = rel + 2
	}
	if cache != nil {
		cache.blockCloseWork += scanned
		if cache.blockCloseWork > len(text) {
			cache.allBlockCloses = buildAllBlockCloses(text)
			cache.allBlockClosesBuilt = true
			return pos
		}
		if pos < 0 {
			cache.blockCloseInit = true
			cache.blockCloseSearchFrom = from
			cache.nextBlockClosePos = -1
		} else if span := pos - from; span >= 16 {
			if !cache.blockCloseInit || (cache.nextBlockClosePos >= 0 && (from > cache.nextBlockClosePos || span > cache.nextBlockClosePos-cache.blockCloseSearchFrom)) {
				cache.blockCloseInit = true
				cache.blockCloseSearchFrom = from
				cache.nextBlockClosePos = pos
			}
		}
	}
	return pos
}

// findClosingFenceFrom 查找 text[from:] 之后首个匹配 openFence 的闭合围栏行起始位置（无则返回 -1）。
// 若此前已对同一围栏扫过更靠后的区间，则仅向前补扫未覆盖前缀并向左扩展缓存起点，保证围栏内每行至多扫描一次。
func findClosingFenceFrom(text string, from int, openFence fenceState, cache *lineSpanCache) int {
	if openFence.char == 0 {
		return -1
	}
	scanLimit := len(text)
	reuseTail := false
	cachedTailPos := -1
	if cache != nil && cache.fenceCloseInit && cache.fenceCloseState == openFence {
		if from >= cache.fenceCloseSearchFrom {
			if cache.nextFenceClosePos < 0 || from <= cache.nextFenceClosePos {
				return cache.nextFenceClosePos
			}
		} else {
			scanLimit = cache.fenceCloseSearchFrom
			reuseTail = true
			cachedTailPos = cache.nextFenceClosePos
		}
	}
	pos := -1
	for p := from; p < len(text); {
		le := findLineEnd(text, p)
		nextLine := advancePastNewline(text, le)
		if nextLine >= len(text) {
			break
		}
		if reuseTail && nextLine > scanLimit {
			pos = cachedTailPos
			break
		}
		nextEnd := findLineEnd(text, nextLine)
		if isClosingFenceLine(text, nextLine, nextEnd, openFence) {
			pos = nextLine
			break
		}
		p = nextLine
	}
	if cache != nil {
		cache.fenceCloseInit = true
		cache.fenceCloseState = openFence
		cache.fenceCloseSearchFrom = from
		cache.nextFenceClosePos = pos
	}
	return pos
}

// skipExprWhitespaceWithWork 跳过表达式间的全部水平/垂直与 Unicode 空白及换行，
// 在围栏内使用流式 isClosingFenceAt 检测闭合围栏（避免先扫整行 findLineEnd），并累计真实扫描字节数。
func skipExprWhitespaceWithWork(text string, pos int, openFence fenceState) (next int, crossedNewline bool, crossedFence bool, work int) {
	p := pos
	probeWork := 0
	for p < len(text) {
		sz, isPhysNL, isLineTerm := nextExprWhitespaceRune(text, p)
		if sz == 0 {
			return p, crossedNewline, false, (p - pos) + probeWork
		}
		p += sz
		if isLineTerm {
			crossedNewline = true
		}
		if isPhysNL && openFence.char != 0 {
			matched, scanned := isClosingFenceAt(text, p, openFence)
			probeWork += scanned
			if matched {
				return p, true, true, (p - pos) + probeWork
			}
		}
	}
	return p, crossedNewline, false, (p - pos) + probeWork
}

// skipExprWhitespaceCached 按实际扫描总成本（含空白跨度与围栏闭合探测字节数）缓存较重的共享空白/换行位置，
// 仅在扫描成本 >= 16 时按位置惰性写入映射表，避免单槽覆盖同时在普通短空白上保持零分配。
func skipExprWhitespaceCached(text string, pos int, openFence fenceState, cache *lineSpanCache) (next int, crossedNewline bool, crossedFence bool) {
	key := wsJumpKey{pos: pos, openFence: openFence}
	if cache != nil && cache.wsJumps != nil {
		if hit, ok := cache.wsJumps[key]; ok {
			return hit.next, hit.crossedNL, hit.crossedFence
		}
	}
	var work int
	next, crossedNewline, crossedFence, work = skipExprWhitespaceWithWork(text, pos, openFence)
	if cache != nil && work >= 16 {
		if cache.wsJumps == nil {
			cache.wsJumps = make(map[wsJumpKey]wsJumpVal)
		}
		cache.wsJumps[key] = wsJumpVal{
			next:         next,
			crossedNL:    crossedNewline,
			crossedFence: crossedFence,
		}
	}
	return next, crossedNewline, crossedFence
}

// skipExprTrivia 统一跳过表达式间空白与代码注释（/* ... */、// ...、-- ... 与受上下文约束的 # ...）：
//   - 围栏内部严格在闭合围栏行停步（含跨行块注释内部检查）；
//   - 围栏外部的 Markdown 水平分隔线 `---` 与行首标题 `#` 不按注释跳过；
//   - 当 allowBareDashDash=false 时（位于运算符之前且为完整占位符），不把 CLI 长参数（如 --header/--data）误判为 SQL 注释；
//   - 块注释换行检测严格限定在 closePos 以内，链式注释经 cache.triviaJumps 压缩跳转，长共享空白后缀经 skipExprWhitespaceCached 复用，确保严格 O(N)。
func skipExprTrivia(text string, pos int, openFence fenceState, allowNewlineHashComment, allowBareDashDash, onNewLine bool, cache *lineSpanCache) (next int, crossedNewline, crossedFence, sawComment, endedWithSpace bool) {
	p := pos
	var visitedBuf [8]triviaJumpKey
	visited := visitedBuf[:0]
	recordJumps := func(res triviaJumpVal) {
		if cache == nil || len(visited) < 2 {
			return
		}
		if cache.triviaJumps == nil {
			cache.triviaJumps = make(map[triviaJumpKey]triviaJumpVal)
		}
		for _, k := range visited {
			cache.triviaJumps[k] = res
		}
	}
	for p < len(text) {
		beforeWS := p
		nextP, nl, fence := skipExprWhitespaceCached(text, p, openFence, cache)
		endedWithSpace = nextP > beforeWS
		if nl {
			crossedNewline = true
			onNewLine = true
		}
		if fence || nextP >= len(text) {
			recordJumps(triviaJumpVal{next: nextP, crossedNL: crossedNewline, crossedFence: fence, sawComment: true, endedWithSpace: endedWithSpace})
			return nextP, crossedNewline, fence, sawComment, endedWithSpace
		}
		p = nextP
		key := triviaJumpKey{
			pos:               p,
			openFence:         openFence,
			allowNewlineHash:  allowNewlineHashComment,
			allowBareDashDash: allowBareDashDash,
			onNewLine:         onNewLine,
		}
		if cache != nil && cache.triviaJumps != nil {
			if hit, ok := cache.triviaJumps[key]; ok {
				res := triviaJumpVal{
					next:           hit.next,
					crossedNL:      crossedNewline || hit.crossedNL,
					crossedFence:   hit.crossedFence,
					sawComment:     sawComment || hit.sawComment,
					endedWithSpace: hit.endedWithSpace,
				}
				recordJumps(res)
				return res.next, res.crossedNL, res.crossedFence, res.sawComment, res.endedWithSpace
			}
		}
		b := text[p]
		if b == '/' && p+1 < len(text) && text[p+1] == '*' {
			closePos := findBlockCommentClose(text, p+2, cache)
			if closePos < 0 {
				break
			}
			if findLineTerminatorBounded(text, p+2, closePos, cache) < closePos {
				if openFence.char != 0 {
					if fencePos := findClosingFenceFrom(text, p+2, openFence, cache); fencePos >= 0 && fencePos < closePos {
						res := triviaJumpVal{next: fencePos, crossedNL: true, crossedFence: true, sawComment: true, endedWithSpace: false}
						visited = append(visited, key)
						recordJumps(res)
						return fencePos, true, true, sawComment, false
					}
				}
				crossedNewline = true
				onNewLine = true
			}
			visited = append(visited, key)
			sawComment = true
			p = closePos + 2
			continue
		}
		if b == '/' && p+1 < len(text) && text[p+1] == '/' {
			visited = append(visited, key)
			sawComment = true
			p = skipToLineTerminator(text, p+2, cache)
			continue
		}
		if b == '-' && p+1 < len(text) && text[p+1] == '-' {
			// 围栏外部的 Markdown 水平分隔线 `---` 不作为 SQL/Lua 行注释跳过。
			if openFence.char == 0 && p+2 < len(text) && text[p+2] == '-' {
				break
			}
			// 完整占位符且位于运算符之前时，仅将 `--` 后接空白或行尾视作 SQL 注释，不吞并 CLI 参数（如 --header）。
			if !allowBareDashDash && p+2 < len(text) && !isExprWhitespaceAt(text, p+2) {
				break
			}
			visited = append(visited, key)
			sawComment = true
			p = skipToLineTerminator(text, p+2, cache)
			continue
		}
		if b == '#' && (openFence.char != 0 || !onNewLine || allowNewlineHashComment) {
			visited = append(visited, key)
			sawComment = true
			p = skipToLineTerminator(text, p+1, cache)
			continue
		}
		break
	}
	if len(visited) >= 2 {
		recordJumps(triviaJumpVal{next: p, crossedNL: crossedNewline, crossedFence: false, sawComment: true, endedWithSpace: endedWithSpace})
	}
	return p, crossedNewline, false, sawComment, endedWithSpace
}

// startsWithQuotedLiteral 统一识别表达式右操作数中的字符串字面量拼接形态：
//   - 有限剥离前缀表达式空白（含扩展 ASCII/Unicode 空白）、括号 '('、一元 '+' 以及代码注释（/* ... */、// ...、-- ...，
//     以及代码围栏内、同行运算符后或空值/独立 Bearer 上下文中的 # ... 行注释；围栏外行首 Markdown 标题 # 与分隔线 --- 不按注释跳过）；
//   - 通过 cache.exprMemo 对经过 '(' / '+' 的表达式前缀状态记忆化，消除共享表达式尾部（如多层 `(/*x*/`）的重复遍历；
//   - 命中引号/反引号字面量或 Bash $'...'/$"..." 时返回 true。
func startsWithQuotedLiteral(text string, pos int, openFence fenceState, allowNewlineHashComment bool, onNewLine bool, cache *lineSpanCache) bool {
	entryKey := exprPrefixKey{
		pos:       pos,
		openFence: openFence,
		allowHash: allowNewlineHashComment,
		onNewLine: onNewLine,
		kind:      exprPrefixQuotedLiteral,
	}
	if cache != nil && cache.exprMemo != nil {
		if res, ok := cache.exprMemo[entryKey]; ok {
			return res
		}
	}
	p := pos
	var visitedBuf [8]exprPrefixKey
	visited := visitedBuf[:0]
	record := func(res bool) bool {
		if cache != nil && len(visited) > 0 {
			if cache.exprMemo == nil {
				cache.exprMemo = make(map[exprPrefixKey]bool)
			}
			cache.exprMemo[entryKey] = res
			for _, k := range visited {
				cache.exprMemo[k] = res
			}
		}
		return res
	}
	for p < len(text) {
		var crossedNL, fence bool
		p, crossedNL, fence, _, _ = skipExprTrivia(text, p, openFence, allowNewlineHashComment, true, onNewLine, cache)
		if fence || p >= len(text) {
			return record(false)
		}
		if crossedNL {
			onNewLine = true
		}
		b := text[p]
		if b == '(' || b == '+' {
			key := exprPrefixKey{
				pos:       p,
				openFence: openFence,
				allowHash: allowNewlineHashComment,
				onNewLine: onNewLine,
				kind:      exprPrefixQuotedLiteral,
			}
			if cache != nil && cache.exprMemo != nil {
				if res, ok := cache.exprMemo[key]; ok {
					return record(res)
				}
			}
			if cache != nil {
				cache.exprSteps++
			}
			visited = append(visited, key)
			p++
			continue
		}
		break
	}
	if p >= len(text) {
		return record(false)
	}
	if isQuoteOrBacktick(text[p]) {
		return record(true)
	}
	return record(text[p] == '$' && p+1 < len(text) && (text[p+1] == '\'' || text[p+1] == '"'))
}

// skipProseAfterPeriod 在紧贴引号的句末单点号之后跳过空白：
//   - 围栏代码块内部（openFence.char != 0）：仅在命中匹配闭合围栏行或 EOF 时结束，空行绝不触发 Markdown 正文分段；
//   - 围栏代码块外部（openFence.char == 0）：识别顶层或当前活跃列表容器内的合法开启围栏行，
//     以及完整占位符在空行分段后另起的行内代码段落（不含单/双引号或括号/一元加号包裹的引号字面量）。
func skipProseAfterPeriod(text string, pos int, openFence fenceState, lists *listIndentStack, kind quotedHeaderKind) (next int, endedProse bool) {
	p := pos
	newlines := 0
	for p < len(text) {
		sz, isPhysNL, _ := nextExprWhitespaceRune(text, p)
		if sz == 0 {
			if openFence.char == 0 && newlines >= 2 && kind == quotedHeaderPlaceholder && text[p] == '`' {
				return p, true
			}
			return p, false
		}
		p += sz
		if isPhysNL {
			newlines++
			le := findLineEnd(text, p)
			if openFence.char != 0 {
				if isClosingFenceLine(text, p, le, openFence) {
					return p, true
				}
			} else if lists.matchesOpeningFence(text, p, le) {
				return p, true
			}
		}
	}
	return p, true
}

// isCodeVarExprStart 判断 pos 处是否为合法的代码变量表达式起始（仅用于独立 'Bearer ' / "Bearer " 字面量的 '+' 拼接）：
// 复用 skipExprTrivia 归一化前置空白与代码注释，支持普通标识符（accessToken、_tok）、$ 前缀变量（$accessToken）、
// 及零或多层括号包裹的同类变量表达式（(accessToken)、($accessToken)、/* note */ accessToken），
// 并经 cache.exprMemo 记忆化括号前缀路径以避免共享表达式尾部重复遍历；
// 同时拒绝引号/反引号字面量、空括号 ()、一元 '+'、Bash ANSI-C 字符串 $'...' 与数字字面量。
func isCodeVarExprStart(text string, pos int, openFence fenceState, allowHashComment, onNewLine bool, cache *lineSpanCache) bool {
	entryKey := exprPrefixKey{
		pos:       pos,
		openFence: openFence,
		allowHash: allowHashComment,
		onNewLine: onNewLine,
		kind:      exprPrefixCodeVar,
	}
	if cache != nil && cache.exprMemo != nil {
		if res, ok := cache.exprMemo[entryKey]; ok {
			return res
		}
	}
	p := pos
	var visitedBuf [8]exprPrefixKey
	visited := visitedBuf[:0]
	record := func(res bool) bool {
		if cache != nil && len(visited) > 0 {
			if cache.exprMemo == nil {
				cache.exprMemo = make(map[exprPrefixKey]bool)
			}
			cache.exprMemo[entryKey] = res
			for _, k := range visited {
				cache.exprMemo[k] = res
			}
		}
		return res
	}
	for p < len(text) {
		var crossedNL, fence bool
		p, crossedNL, fence, _, _ = skipExprTrivia(text, p, openFence, allowHashComment, true, onNewLine, cache)
		if fence || p >= len(text) {
			return record(false)
		}
		if crossedNL {
			onNewLine = true
		}
		if text[p] == '(' {
			key := exprPrefixKey{
				pos:       p,
				openFence: openFence,
				allowHash: allowHashComment,
				onNewLine: onNewLine,
				kind:      exprPrefixCodeVar,
			}
			if cache != nil && cache.exprMemo != nil {
				if res, ok := cache.exprMemo[key]; ok {
					return record(res)
				}
			}
			if cache != nil {
				cache.exprSteps++
			}
			visited = append(visited, key)
			p++
			continue
		}
		break
	}
	if p >= len(text) {
		return record(false)
	}
	b := text[p]
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' {
		return record(true)
	}
	if b == '$' && p+1 < len(text) {
		next := text[p+1]
		return record((next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') || next == '_' || next == '$')
	}
	return record(false)
}

// isQuotedHeaderEndBoundary 统一校验文本模式下闭合引号后的表达式与正文边界：
// 所有表达式空白（含 ASCII 扩展与 Unicode 空白，物理换行遇匹配闭合围栏即停止）先统一归一化，再通过单一运算符与字符串字面量规则分类，
// 保证变量/数字/Markdown/Shell 上下文与直接/括号/一元加号/注释引导的引号字面量在所有空白格式下的判定完全一致。
func isQuotedHeaderEndBoundary(text string, pos int, span codeSpan, cache *lineSpanCache, kind quotedHeaderKind) (int, bool) {
	if pos >= len(text) {
		return pos, true
	}

	// 1) 紧邻闭合引号的已确认行内代码段闭合定界符或未配对反引号按原位置判定。
	if span.valid() && pos == span.closeStart {
		return isValidCompoundProseEndCached(text, span.closeEnd(), codeSpan{}, false, cache)
	}
	if text[pos] == '`' {
		return pos, false
	}

	openFence := cache.openFence
	lists := &cache.fences.lists
	allowHashComment := kind != quotedHeaderPlaceholder

	hadSpace := isExprWhitespaceAt(text, pos)
	p, _, crossedFence, sawComment, endedWithSpace := skipExprTrivia(text, pos, openFence, allowHashComment, kind != quotedHeaderPlaceholder, false, cache)
	if crossedFence || p >= len(text) {
		return pos, true
	}

	// 2) 统一运算符与表达式边界分类（不区分闭合引号与运算符之间是否存在空白/换行）。
	switch text[p] {
	case '|':
		isDouble := p+1 < len(text) && text[p+1] == '|'
		next := p + 1
		if isDouble {
			next++
		}
		if kind != quotedHeaderPlaceholder {
			// 空值 Header / 独立 Bearer 字面量一律禁止 | 与 || 拼接。
			return pos, false
		}
		after, afterNewline, fence := skipExprWhitespaceCached(text, next, openFence, cache)
		if !isDouble {
			// Markdown 表格末行以单 '|' 结束：抵 EOF、围栏闭合，或在围栏外跨行后开启顶层/列表内新围栏代码块时均放行。
			if fence || after >= len(text) {
				return pos, true
			}
			if openFence.char == 0 && afterNewline {
				ls := findLineStart(text, after)
				if lists.matchesOpeningFence(text, ls, findLineEnd(text, ls)) {
					return pos, true
				}
			}
		}
		if fence || after >= len(text) || startsWithQuotedLiteral(text, after, openFence, allowHashComment, afterNewline, cache) {
			return pos, false
		}
		return pos, true

	case '&':
		isDouble := p+1 < len(text) && text[p+1] == '&'
		next := p + 1
		if isDouble {
			next++
		}
		if kind != quotedHeaderPlaceholder {
			// 空值 Header / 独立 Bearer 字面量一律禁止 & 与 && 拼接。
			return pos, false
		}
		if isDouble {
			after, afterNewline, fence := skipExprWhitespaceCached(text, next, openFence, cache)
			if fence || after >= len(text) || startsWithQuotedLiteral(text, after, openFence, allowHashComment, afterNewline, cache) {
				return pos, false
			}
			return pos, true
		}
		// Shell 合并重定向 &> / &>>：拒绝后接直接/括号引号字面量或悬空无目标，放行 &>/dev/null、&>2026.log 等合法目标。
		if next < len(text) && text[next] == '>' {
			redirEnd := next + 1
			if redirEnd < len(text) && text[redirEnd] == '>' {
				redirEnd++
			}
			after, afterNewline, fence := skipExprWhitespaceCached(text, redirEnd, openFence, cache)
			if fence || after >= len(text) || startsWithQuotedLiteral(text, after, openFence, allowHashComment, afterNewline, cache) {
				return pos, false
			}
			return pos, true
		}
		// 单个 '&'（Shell 后台分隔符，支持 ` &`、` & echo`、` &echo`、`&echo`、` & (echo ok)`、` & (2>/dev/null echo ok)`），
		// 统一拦截直接与单/多层括号包裹的引号/反引号字面量拼接。
		after, afterNewline, fence := skipExprWhitespaceCached(text, next, openFence, cache)
		if !fence && after < len(text) && startsWithQuotedLiteral(text, after, openFence, allowHashComment, afterNewline, cache) {
			return pos, false
		}
		return pos, true

	case '+':
		after, afterNewline, fence := skipExprWhitespaceCached(text, p+1, openFence, cache)
		if fence || after >= len(text) || startsWithQuotedLiteral(text, after, openFence, allowHashComment, afterNewline, cache) {
			return pos, false
		}
		switch kind {
		case quotedHeaderEmpty:
			// 空值 Authorization Header 无论空白/换行一律禁止 + 拼接。
			return pos, false
		case quotedHeaderBareBearer:
			// 独立 'Bearer ' / "Bearer " 代码字面量仅放行合法代码变量表达式拼接（支持前置注释与括号，如 /* runtime */ accessToken、$accessToken、(accessToken)）。
			if !isCodeVarExprStart(text, after, openFence, allowHashComment, afterNewline, cache) {
				return pos, false
			}
			return pos, true
		default:
			// 完整占位符 Header 统一拒绝引号/反引号及括号/一元加号/注释引导的引号字面量，放行变量拼接与任意缩进的 Markdown `+ ` 列表项。
			return pos, true
		}

	case ',':
		if kind != quotedHeaderPlaceholder {
			after, afterNewline, fence := skipExprWhitespaceCached(text, p+1, openFence, cache)
			if !fence && after < len(text) && startsWithQuotedLiteral(text, after, openFence, allowHashComment, afterNewline, cache) {
				return pos, false
			}
		}
		return pos, true

	case ';':
		if kind != quotedHeaderPlaceholder {
			// 空值 Header / 独立 Bearer 字面量仅允许语句结尾分号（其后为空白/换行/EOF 且非引号字面量）。
			if p+1 < len(text) && !isExprWhitespaceAt(text, p+1) {
				return pos, false
			}
		}
		after, afterNewline, fence := skipExprWhitespaceCached(text, p+1, openFence, cache)
		if !fence && after < len(text) && startsWithQuotedLiteral(text, after, openFence, allowHashComment, afterNewline, cache) {
			return pos, false
		}
		return pos, true

	case '.':
		isDouble := p+1 < len(text) && text[p+1] == '.'
		next := p + 1
		if isDouble {
			next++
		}
		// 紧贴闭合引号的单个 '.' 后接 EOF、围栏边界，或围栏外空行分段后的行内代码段落时，视为正常句末标点（统一识别扩展表达式空白）。
		if !isDouble && !hadSpace && !sawComment {
			if next >= len(text) {
				return next, true
			}
			if isHardProseTerminator(text, next) || isExprWhitespaceAt(text, next) {
				if _, endedProse := skipProseAfterPeriod(text, next, openFence, lists, kind); endedProse {
					return next, true
				}
			}
		}
		after, afterNewline, fence := skipExprWhitespaceCached(text, next, openFence, cache)
		if fence {
			return pos, !isDouble && !hadSpace && !sawComment
		}
		if after >= len(text) || startsWithQuotedLiteral(text, after, openFence, allowHashComment, afterNewline, cache) {
			return pos, false
		}
		// 点号与双点号在围栏内外与所有空白排版下统一拒绝直接/括号/一元加号/注释引导的引号字面量，
		// 放行代码变量拼接（$encoded、encode_base64()、encoded）、相对路径（./、../）及普通 Markdown 正文/分隔线/表格/链接/标题/列表。
		return pos, true

	case '\'', '"', '`':
		// 空白或紧邻之后出现另一个引号/反引号字面量：空值/独立 Bearer 拒绝隐式相邻字符串拼接；
		// 完整占位符后仅允许经空白分隔且未跨过代码注释的独立参数（如 curl -H "Authorization: Bearer ${TOKEN}" "https://..."），拒绝紧贴或注释隔开的相邻字面量拼接。
		if kind != quotedHeaderPlaceholder || !hadSpace || sawComment {
			return pos, false
		}
		return pos, true

	case '$':
		if p+1 < len(text) && (text[p+1] == '\'' || text[p+1] == '"') {
			if kind != quotedHeaderPlaceholder || !hadSpace || sawComment {
				return pos, false
			}
			return pos, true
		}
	}

	// 3) 非运算符场景：若有空白分隔直接视为独立词元结束；若紧贴闭合引号则要求满足合法组合正文结束（如 }}、])、）。等）。
	if hadSpace || endedWithSpace {
		return pos, true
	}
	if sawComment {
		return isValidCompoundProseEndCached(text, p, span, false, cache)
	}
	return isValidCompoundProseEndCached(text, pos, span, false, cache)
}

func isPlaceholderBoundary(text string, pos int, span codeSpan, cache *lineSpanCache) bool {
	if pos >= len(text) {
		return true
	}
	b := text[pos]
	if b == '"' || b == '\'' {
		_, ok := isQuotedHeaderEndBoundary(text, pos+1, span, cache, quotedHeaderPlaceholder)
		return ok
	}
	if span.valid() && pos == span.closeStart {
		_, ok := isValidCompoundProseEnd(text, span.closeEnd(), codeSpan{}, false)
		return ok
	}
	if b == '`' {
		return false
	}
	_, ok := isValidCompoundProseEnd(text, pos, span, false)
	return ok
}

// matchCompletePlaceholderAt 从 text[pos:] 起始位置线性匹配完整的结构化占位符（${VAR}、{{VAR}} 或 <Label>），
// 不设 258 字节截断窗口也不人为限制环境变量/模板变量名长度；匹配后直接核验真实原文中的后续边界字符。
func matchCompletePlaceholderAt(text string, pos int, span codeSpan, cache *lineSpanCache) (int, bool) {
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
	if !isPlaceholderBoundary(text, end, span, cache) {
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
	var spanCache lineSpanCache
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
		// 结构化配置值中禁止任何带值的 Authorization: Bearer/Basic/Token（与 containsBearerCredential 保持对称，零豁免）。
		if strictStructured {
			return true
		}
		span := spanCache.spanContaining(text, start)
		hasNewline := strings.ContainsAny(text[start:end], "\r\n")
		openQuote := headerOpeningQuote(text, start, end, span)

		if openQuote != 0 {
			if openQuote == '`' {
				if hasNewline || !span.valid() {
					return true
				}
				if end == span.closeStart {
					nextOff, ok := isValidCompoundProseEnd(text, span.closeEnd(), codeSpan{}, false)
					if !ok {
						return true
					}
					offset = nextOff
					continue
				}
				phEnd, ok := matchCompletePlaceholderAt(text, end, span, &spanCache)
				if !ok {
					return true
				}
				p := skipHorizontalSpace(text, phEnd)
				if p != span.closeStart {
					return true
				}
				nextOff, ok := isValidCompoundProseEnd(text, span.closeEnd(), codeSpan{}, false)
				if !ok {
					return true
				}
				offset = nextOff
				continue
			}
			// 外层或方案前已有单/双引号：空值严禁放行 Shell 管道/连接符与任意空白/跨行/逗号分隔拼接。
			if text[end] == openQuote {
				nextOff, ok := isQuotedHeaderEndBoundary(text, end+1, span, &spanCache, quotedHeaderEmpty)
				if hasNewline || !ok {
					return true
				}
				offset = nextOff
				continue
			}
			if hasNewline {
				return true
			}
			phEnd, ok := matchCompletePlaceholderAt(text, end, span, &spanCache)
			if !ok {
				return true
			}
			p := skipHorizontalSpace(text, phEnd)
			if p >= len(text) || text[p] != openQuote {
				return true
			}
			nextOff, ok := isQuotedHeaderEndBoundary(text, p+1, span, &spanCache, quotedHeaderPlaceholder)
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
				nextOff, ok := isQuotedHeaderEndBoundary(text, p+1, span, &spanCache, quotedHeaderEmpty)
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
					nextOff, ok := isQuotedHeaderEndBoundary(text, nextNonWS+1, span, &spanCache, quotedHeaderEmpty)
					if !ok {
						return true
					}
					offset = nextOff
					continue
				}
				return true
			}
			if hasNewline {
				return true
			}
			phEnd, ok := matchCompletePlaceholderAt(text, p, span, &spanCache)
			if !ok {
				return true
			}
			closePos := skipHorizontalSpace(text, phEnd)
			if closePos >= len(text) || text[closePos] != q {
				return true
			}
			nextOff, ok := isQuotedHeaderEndBoundary(text, closePos+1, span, &spanCache, quotedHeaderPlaceholder)
			if !ok {
				return true
			}
			offset = nextOff
			continue
		}

		// 无引号独立认证值：由于前缀以贪婪 \s+ 结尾，text[end] 必然是非空白字符。
		if hasNewline {
			return true
		}
		phEnd, ok := matchCompletePlaceholderAt(text, end, span, &spanCache)
		if !ok {
			return true
		}
		p := skipHorizontalSpace(text, phEnd)
		if p < len(text) {
			if isHardProseTerminator(text, p) {
				offset = p
				continue
			}
			if span.valid() && p == span.closeStart {
				nextOff, ok := isValidCompoundProseEnd(text, span.closeEnd(), codeSpan{}, false)
				if !ok {
					return true
				}
				offset = nextOff
				continue
			}
			if text[p] == '`' {
				return true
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
			nextOff, ok := isValidCompoundProseEnd(text, p+closeSize, span, isCJKClosingBracket(closeRune))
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

func headerOpeningQuote(text string, start, end int, span codeSpan) byte {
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
			// 直接按已确认代码段起止坐标 O(1) 判断是否紧邻开启反引号，绝不向历史位置重复回扫。
			if span.valid() && span.openEnd == start {
				return '`'
			}
		}
	}
	return 0
}

func containsBearerCredential(text string, strictStructured bool) bool {
	var spanCache lineSpanCache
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
		// 结构化配置值中禁止任何带值的 Bearer（与 containsAuthHeaderCredential 保持对称，零豁免）。
		if strictStructured {
			return true
		}
		span := spanCache.spanContaining(text, start)
		hasNewline := strings.ContainsAny(text[start:end], "\r\n")

		// 1) 代码字符串字面量拼接（仅当配对起始引号或已确认的等长开启反引号紧贴 "Bearer" 之前，且闭合后无非法拼接）不视作凭据。
		if !hasNewline {
			if (text[end] == '\'' || text[end] == '"') && start > 0 && text[start-1] == text[end] {
				if nextOff, ok := isQuotedHeaderEndBoundary(text, end+1, span, &spanCache, quotedHeaderBareBearer); ok {
					offset = nextOff
					continue
				}
			}
			if span.valid() && span.openEnd == start && end == span.closeStart {
				if nextOff, ok := isValidCompoundProseEnd(text, span.closeEnd(), codeSpan{}, false); ok {
					offset = nextOff
					continue
				}
			}
		}

		// 2) 同一行文本允许完整的结构化占位符（${VAR}、{{VAR}}、<Label>），且直接核验原文后续边界。
		if !hasNewline {
			if phEnd, ok := matchCompletePlaceholderAt(text, end, span, &spanCache); ok {
				offset = phEnd
				continue
			}
		}

		// 3) 候选值以单/双引号或反引号起始：同一行仅放行包裹完整占位符的已确认反引号代码段（如 Use Bearer `<JWT Token>`）或空引号，
		// 其余非空明文（如 Bearer "+CANARY"、Use Bearer `CANARY987654`、Use ``Bearer ` CANARY ` ``）一律拦截。
		if text[end] == '\'' || text[end] == '"' {
			q := text[end]
			p := skipHorizontalSpace(text, end+1)
			if !hasNewline && p < len(text) && text[p] == q {
				if nextOff, ok := isQuotedHeaderEndBoundary(text, p+1, span, &spanCache, quotedHeaderEmpty); ok {
					offset = nextOff
					continue
				}
			}
			return true
		}
		if text[end] == '`' {
			if hasNewline || span.valid() {
				return true
			}
			// 使用同一套 lineSpanCache 确认 text[end:] 处反引号是否开启了真实配对的代码段（支持单/多反引号）。
			innerSpan := spanCache.spanStartingAt(text, end)
			if !innerSpan.valid() {
				return true
			}
			p := skipHorizontalSpace(text, innerSpan.openEnd)
			phEnd, ok := matchCompletePlaceholderAt(text, p, innerSpan, &spanCache)
			if !ok {
				return true
			}
			closePos := skipHorizontalSpace(text, phEnd)
			if closePos != innerSpan.closeStart {
				return true
			}
			nextOff, ok := isValidCompoundProseEnd(text, innerSpan.closeEnd(), codeSpan{}, false)
			if !ok {
				return true
			}
			offset = nextOff
			continue
		}

		// 4) 其他非空白起始字符：跨行模式直接拒绝；自然语言模式仅放行严格限定的同一行认证术语词。
		if hasNewline {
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
