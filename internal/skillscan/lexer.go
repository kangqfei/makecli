// [INPUT]: 脚本文本与逻辑命令。
// [OUTPUT]: 排除注释和提示文案，识别续行、动态求值与管道执行。
// [POS]: Context 与 makecli 共享的词法扫描。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package skillscan

import (
	"regexp"
	"strings"
)

var (
	remotePipeExecLineRe = regexp.MustCompile(`(?i)\b(curl|wget)\b[^\n|]+\|\s*(/usr/bin/|/bin/)?(ba|z)?sh\b|\b(curl|wget)\b[^\n|]+\|\s*(/usr/bin/|/bin/)?(python3?|node)\b`)
	scriptDynamicEvalRe  = regexp.MustCompile(`(?i)(^|[;&|(\s])(eval\s+|(ba|z)?sh\s+-[a-z]*c\b|source\s+<\(|\.\s+<\()`)
	indirect             = regexp.MustCompile(`(?i)\b(os\.system|os\.popen|subprocess\.\w+|child_process\.exec|system|exec|popen)\s*\(`)
)

func Pipe(lines []string) *Finding {
	first := 0
	dynamic := false
	for i := 0; i < len(lines); {
		line := i + 1
		raw, code, n := nextShellCommand(lines[i:])
		i += n
		dynamic = dynamic || scriptDynamicEvalRe.MatchString(code) || indirect.MatchString(code)
		if remotePipeExecLineRe.MatchString(code) {
			return &Finding{"remote_pipe_exec", "远程下载管道执行", line}
		}
		if first == 0 && remotePipeExecLineRe.MatchString(raw) {
			first = line
		}
	}
	if first > 0 && dynamic {
		return &Finding{"remote_pipe_exec_dynamic_eval", "动态执行远端下载命令", first}
	}
	return nil
}
func DocumentPipe(lines []string) int {
	for i := 0; i < len(lines); {
		raw, _, n := nextShellCommand(lines[i:])
		if remotePipeExecLineRe.MatchString(raw) || remotePipeExecLineRe.MatchString(lines[i]) {
			return i + 1
		}
		i += n
	}
	return 0
}

// nextShellCommand 同步拼接去注释的原文与可执行骨架，按消耗的物理行数定位下一条命令。
// 反斜线换行直接消去（允许拆分单词），管道和布尔操作符后保留分隔，并跳过空行及注释。
func nextShellCommand(lines []string) (command, skeleton string, consumed int) {
	var raw, code strings.Builder
	var lexer shellCommandLexer
	waitingOperand := false
	for _, line := range lines {
		consumed++
		text, executable, escaped := lexer.scanLine(strings.TrimSuffix(line, "\r"))
		raw.WriteString(text)
		code.WriteString(executable)
		if strings.TrimSpace(text) != "" {
			tail := strings.TrimRight(executable, " \t")
			rawTail := strings.TrimRight(text, " \t")
			waitingOperand = (strings.HasSuffix(tail, "|") && strings.HasSuffix(rawTail, "|")) ||
				(strings.HasSuffix(tail, "&&") && strings.HasSuffix(rawTail, "&&"))
		}
		if escaped {
			continue
		}
		if !waitingOperand {
			break
		}
		raw.WriteByte(' ')
		code.WriteByte(' ')
	}
	return raw.String(), code.String(), consumed
}

type shellCommandLexer struct {
	inSingle, inDouble, inBacktick bool
	cmdSubDepth                    int
}

// 引号内只保留命令替换。注释或单引号中的反斜线不能吞掉下一条独立命令。
func (lexer *shellCommandLexer) scanLine(line string) (text, skeleton string, escaped bool) {
	var out strings.Builder
	out.Grow(len(line))
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if lexer.inSingle {
			if ch == '\'' {
				lexer.inSingle = false
				out.WriteByte(' ')
			}
			continue
		}
		if ch == '\\' && i+1 == len(line) {
			return line[:i], out.String(), true
		}
		if lexer.inDouble && lexer.cmdSubDepth == 0 && !lexer.inBacktick {
			if ch == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if ch == '"' {
				lexer.inDouble = false
				out.WriteByte(' ')
				continue
			}
			if ch == '$' && i+1 < len(line) && line[i+1] == '(' {
				lexer.cmdSubDepth++
				out.WriteString(" $(")
				i++
				continue
			}
			if ch == '`' {
				lexer.inBacktick = true
				out.WriteByte(' ')
				continue
			}
			continue
		}
		if ch == '\\' && i+1 < len(line) {
			i++
			out.WriteByte(' ')
			continue
		}
		if lexer.inBacktick && ch == '`' {
			lexer.inBacktick = false
			out.WriteByte(' ')
			continue
		}
		if lexer.cmdSubDepth > 0 {
			if ch == '(' {
				lexer.cmdSubDepth++
			} else if ch == ')' {
				lexer.cmdSubDepth--
				if lexer.cmdSubDepth == 0 {
					out.WriteString(") ")
					continue
				}
			}
		}
		if !lexer.inDouble && lexer.cmdSubDepth == 0 && !lexer.inBacktick {
			if ch == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t' || line[i-1] == ';' || line[i-1] == '(' || line[i-1] == '|' || line[i-1] == '&') {
				return line[:i], out.String(), false
			}
			if ch == '\'' {
				lexer.inSingle = true
				out.WriteByte(' ')
				continue
			}
			if ch == '"' {
				lexer.inDouble = true
				out.WriteByte(' ')
				continue
			}
		}
		out.WriteByte(ch)
	}
	return line, out.String(), false
}
