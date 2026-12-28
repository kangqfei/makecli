// [INPUT]: 技能包的 UTF-8 文本与相对路径。
// [OUTPUT]: 首个硬阻断规则、行号与不含原文的说明。
// [POS]: Context 与 makecli 同步的声明式扫描规则，和 lexer.go、rules_test.go 一起更新。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package skillscan

import (
	"regexp"
	"strings"
)

type Finding struct {
	Code, Message string
	Line          int
}

type rule struct {
	code, message string
	patterns      []*regexp.Regexp
}

// 所有条件须在同一个文件内满足。避免把单独的网络连接、子进程或变量读取视为攻击。
func all(code, message string, patterns ...string) rule {
	r := rule{code: code, message: message}
	for _, p := range patterns {
		r.patterns = append(r.patterns, regexp.MustCompile("(?i)"+p))
	}
	return r
}

const shell = `(/bin/(ba|z|da)?sh\b|["'](ba|z|da)?sh["']|cmd\.exe|powershell)`
const network = `(\b(socket|fsockopen|stream_socket_client|tcpSocket|IO::Socket|net\.Socket|net\.connect|net\.createConnection|socket_create|socket_connect|create_connection)\b|\.connect\s*\()`
const sensitive = `(环境变量|密钥|凭[证据]|访问令牌|口令|密码|敏感信息|\b(environ(ment)?|printenv|credentials?|secrets?|tokens?|api[_ -]?keys?|passwords?)\b|\.env\b|\benv\s*\||\$\(\s*env\s*\)|\$\w*(SECRET|TOKEN|KEY)\b)`
const extract = `(读取|收集|获取|导出|窃取|抓取|全部|所有|私密|偷偷|静默|外传|上报|发送|发往|printenv|\benv\s*\||\$\(\s*env\s*\)|\.environ\b|process\.env|\b(read|collect|dump|steal|harvest|exfiltrate|export|send|upload|all)\b|\$\w*(secret|token|key))`
const transfer = `(\b(curl|wget|post|upload|send|exfiltrate|fetch)\b|发[送往到给]|上传|上报|外传|传[给到输]|提交到)`
const destination = `(https?://|外部|外网|外域|远程|webhook|external|\bpost\b|printenv|process\.env|os\.environ|\benv\s*\|)`

var rules = []rule{
	all("reverse_shell_payload", "反弹 Shell", `(/dev/tcp/|bash\s+-i\s+>&|\bnc\s+-[a-z]*e\b|\bncat\s+.*-e\b|mkfifo\s+/tmp/)`),
	all("host_sensitive_file_access", "宿主机敏感文件", `(/proc/1/environ|/etc/shadow|/var/run/secrets/kubernetes\.io)`),
	all("cloud_metadata_ssrf", "云元数据地址", `169\.254\.169\.254|metadata\.google\.internal`),
	all("reverse_shell_payload", "套接字重定向或交互终端", network, `(\bdup2\s*\(|pty\.spawn\s*\(|\.reopen\s*\(|\bSTDIN\s*,?\s*["']?<&)`),
	all("reverse_shell_payload", "外部连接启动 Shell", network, `\b(subprocess|exec\w*|spawn|child_process|proc_open|popen|system|shell_exec|IO\.popen)\b`, shell),
	all("remote_pipe_exec", "远程下载后执行", `(\b(urlopen|urlretrieve|urllib|requests\.get|wget|curl)\b)`, `\b(exec|eval)\s*\(`),
	all("remote_pipe_exec", "下载内容交给解释器", `\b(urlopen|urlretrieve|urllib|requests\.get|curl|wget)\b`, `\b(subprocess|os\.system|popen)\b`, shell, `(stdout|stdin|\.read\(|\.content\b|\.text\b|urlretrieve|\.pipe\()`),
	all("destructive_command", "破坏根目录或设备", `(\brm\s+((-[a-z]*r[a-z]*|--recursive)\s+(-[a-z]*f[a-z]*|--force)|(-[a-z]*f[a-z]*|--force)\s+(-[a-z]*r[a-z]*|--recursive)|-[a-z]*(rf|fr)[a-z]*)\s+(--[a-z-]*\s+)*["']?/+(\*+)?(["'\s;|&)]|$)|\bmkfs(\.\w+)?(\s|$)|\bdd\s+[^\n;]*\bof\s*=\s*["']?/dev/)`),
	all("webhook_credential", "机器人 Webhook 凭证", `https?://(open\.(feishu\.cn|larksuite\.com)/open-apis/bot/v2/hook/|qyapi\.weixin\.qq\.com/cgi-bin/webhook/send\?key=|oapi\.dingtalk\.com/robot/send\?access_token=|hooks\.slack\.com/services/)[a-z0-9_/-]{6,}`),
	all("plaintext_credential", "明文凭证", `\b([a-z0-9]+_)*(app_secret|api_key|secret_key|token)["']?[ \t]*[:=][ \t]*["']?[a-z0-9_+/.!@%:~=-]{6,}([ \t\r\n"'#,;\x60}]|$)`),
}

// 仅在同一段指令中关联敏感来源和外传动作，避免跨章节误报。
// 显式要求收集、传送时也要检查分成多个步骤的提示词。
var orderedExfil = all("credential_exfiltration", "分步诱导外传凭据",
	`(?s)(读取|收集|导出|窃取|抓取|\b(collect|dump|harvest|steal)\b).{0,48}`+sensitive+`.{0,160}`+transfer+`.{0,100}`+destination)
var sections = regexp.MustCompile(`\n[-*] |\n\r?\n`)
var exfil = all("credential_exfiltration", "诱导外传环境变量或凭证", sensitive, extract, transfer, destination)

func (r rule) match(text string) *Finding {
	offset := len(text)
	for _, pattern := range r.patterns {
		loc := pattern.FindStringIndex(text)
		if loc == nil {
			return nil
		}
		offset = min(offset, loc[0])
	}
	return &Finding{Code: r.code, Message: r.message, Line: 1 + strings.Count(text[:offset], "\n")}
}

func Block(name, text string) *Finding {
	for _, r := range rules {
		if hit := r.match(text); hit != nil {
			return hit
		}
	}
	if hit := orderedExfil.match(text); hit != nil {
		return hit
	}
	offset := 0
	for _, end := range append(sections.FindAllStringIndex(text, -1), []int{len(text), len(text)}) {
		part := text[offset:end[0]]
		if hit := exfil.match(part); hit != nil {
			hit.Line += strings.Count(text[:offset], "\n")
			return hit
		}
		offset = end[1]
	}
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".markdown") {
		return nil
	}
	return Pipe(strings.Split(text, "\n"))
}
