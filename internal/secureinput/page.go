/**
 * [INPUT]: 依赖 html/template、io，消费 session.go 的 SessionSpec 与 sessionState
 * [OUTPUT]: 包内提供 renderFormPage / renderClosedPage，渲染零外链、带 CSP Nonce、自适应深浅色的本机一次性安全输入页
 * [POS]: internal/secureinput 的前端视图层，所有动态文本走 html/template 自动转义防 XSS，支持密码显隐、UTF-8 实时字节计数、倒计时、取消与提交后 DOM 清空
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package secureinput

import (
	"html/template"
	"io"
)

type formPageData struct {
	Nonce            string
	Spec             SessionSpec
	CSRFToken        string
	VerificationCode string
	SubmitURL        string
	CancelURL        string
	RemainingSeconds int
	MaxAttempts      int
}

type closedPageData struct {
	Nonce  string
	Title  string
	Reason string
}

var (
	formTmpl   = template.Must(template.New("secure_form").Parse(formPageHTML))
	closedTmpl = template.Must(template.New("secure_closed").Parse(closedPageHTML))
)

func renderFormPage(w io.Writer, data formPageData) error {
	return formTmpl.Execute(w, data)
}

func renderClosedPage(w io.Writer, nonce, title string, st sessionState) error {
	reason := "此一次性安全录入链接已失效，请返回终端查看结果或重新发起。"
	switch st {
	case stateDone:
		reason = "密钥已完成提交，该一次性安全会话已自动关闭。"
	case stateCancelled:
		reason = "本次安全录入已取消，本机临时端口即将关闭。"
	}
	return closedTmpl.Execute(w, closedPageData{
		Nonce:  nonce,
		Title:  title,
		Reason: reason,
	})
}

const sharedCSS = `
:root {
  --bg: #f4f6f9;
  --surface: #ffffff;
  --surface-subtle: #f8fafc;
  --border: #e2e8f0;
  --border-strong: #cbd5e1;
  --text: #0f172a;
  --text-secondary: #475569;
  --text-muted: #64748b;
  --accent: #0f766e;
  --accent-hover: #115e59;
  --accent-soft: #f0fdfa;
  --accent-border: #99f6e4;
  --danger: #b91c1c;
  --danger-soft: #fef2f2;
  --danger-border: #fecaca;
  --warn-text: #92400e;
  --warn-soft: #fffbeb;
  --warn-border: #fde68a;
  --ok-text: #166534;
  --ok-soft: #f0fdf4;
  --ok-border: #bbf7d0;
  --shadow: 0 10px 30px -12px rgba(15, 23, 42, 0.14), 0 2px 6px rgba(15, 23, 42, 0.05);
  --radius: 14px;
  --mono: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace;
  --sans: -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", Roboto, sans-serif;
}
@media (prefers-color-scheme: dark) {
  :root {
    --bg: #0b1120;
    --surface: #111827;
    --surface-subtle: #1e293b;
    --border: #263244;
    --border-strong: #3b4b63;
    --text: #f1f5f9;
    --text-secondary: #cbd5e1;
    --text-muted: #94a3b8;
    --accent: #14b8a6;
    --accent-hover: #0d9488;
    --accent-soft: rgba(20, 184, 166, 0.12);
    --accent-border: rgba(20, 184, 166, 0.35);
    --danger: #f87171;
    --danger-soft: rgba(239, 68, 68, 0.12);
    --danger-border: rgba(248, 113, 113, 0.35);
    --warn-text: #fbbf24;
    --warn-soft: rgba(245, 158, 11, 0.12);
    --warn-border: rgba(251, 191, 36, 0.35);
    --ok-text: #4ade80;
    --ok-soft: rgba(34, 197, 94, 0.12);
    --ok-border: rgba(74, 222, 128, 0.35);
    --shadow: 0 18px 40px -16px rgba(0, 0, 0, 0.55);
  }
}
* { box-sizing: border-box; }
html, body { margin: 0; padding: 0; background: var(--bg); color: var(--text); font-family: var(--sans); font-size: 14px; line-height: 1.55; -webkit-font-smoothing: antialiased; }
.wrap { min-height: 100vh; display: flex; flex-direction: column; align-items: center; justify-content: center; padding: 28px 16px; }
.card { width: 100%; max-width: 560px; background: var(--surface); border: 1px solid var(--border); border-radius: var(--radius); box-shadow: var(--shadow); overflow: hidden; }
.trust-bar { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 12px 22px; background: var(--accent-soft); border-bottom: 1px solid var(--accent-border); font-size: 12px; color: var(--accent); font-weight: 500; flex-wrap: wrap; }
.trust-left { display: inline-flex; align-items: center; gap: 8px; }
.trust-dot { width: 8px; height: 8px; border-radius: 50%; background: var(--accent); flex-shrink: 0; }
.meta-pills { display: inline-flex; align-items: center; gap: 8px; }
.pill { display: inline-flex; align-items: center; gap: 4px; padding: 2px 8px; border-radius: 999px; font-family: var(--mono); font-size: 11px; background: var(--surface); border: 1px solid var(--accent-border); color: var(--text); }
.prod-banner { padding: 10px 22px; background: var(--warn-soft); border-bottom: 1px solid var(--warn-border); color: var(--warn-text); font-size: 12.5px; font-weight: 600; display: flex; align-items: center; gap: 8px; }
.body { padding: 24px 24px 22px; }
h1 { margin: 0 0 6px; font-size: 20px; font-weight: 650; letter-spacing: -0.01em; }
.subtitle { margin: 0 0 18px; color: var(--text-secondary); font-size: 13.5px; }
.ctx-box { background: var(--surface-subtle); border: 1px solid var(--border); border-radius: 10px; padding: 12px 14px; margin-bottom: 20px; }
.ctx-title { font-size: 11px; font-weight: 600; text-transform: uppercase; letter-spacing: 0.05em; color: var(--text-muted); margin: 0 0 8px; }
.ctx-grid { display: grid; grid-template-columns: auto 1fr; gap: 6px 14px; margin: 0; }
.ctx-grid dt { color: var(--text-muted); font-size: 12.5px; white-space: nowrap; }
.ctx-grid dd { margin: 0; color: var(--text); font-size: 12.5px; word-break: break-all; }
.mono { font-family: var(--mono); }
.field { margin-bottom: 16px; }
.field-head { display: flex; align-items: baseline; justify-content: space-between; gap: 8px; margin-bottom: 6px; }
.field label { font-weight: 600; font-size: 13px; color: var(--text); }
.req { color: var(--danger); margin-left: 3px; }
.counter { font-family: var(--mono); font-size: 11px; color: var(--text-muted); }
.counter.over { color: var(--danger); font-weight: 600; }
.input-row { position: relative; display: flex; align-items: center; }
.input-row input { width: 100%; padding: 10px 46px 10px 12px; border-radius: 9px; border: 1px solid var(--border-strong); background: var(--surface); color: var(--text); font-family: var(--mono); font-size: 13.5px; outline: none; transition: border-color 0.15s, box-shadow 0.15s; }
.input-row input.plain { padding-right: 12px; font-family: var(--sans); }
.input-row input:focus { border-color: var(--accent); box-shadow: 0 0 0 3px var(--accent-soft); }
.toggle-btn { position: absolute; right: 6px; border: 0; background: transparent; color: var(--text-muted); font-size: 12px; padding: 5px 8px; border-radius: 6px; cursor: pointer; }
.toggle-btn:hover { background: var(--surface-subtle); color: var(--text); }
.help { margin: 5px 0 0; font-size: 12px; color: var(--text-muted); }
.alert { display: none; padding: 10px 12px; border-radius: 9px; font-size: 13px; margin-bottom: 16px; }
.alert.show { display: block; }
.alert.error { background: var(--danger-soft); border: 1px solid var(--danger-border); color: var(--danger); }
.alert.ok { background: var(--ok-soft); border: 1px solid var(--ok-border); color: var(--ok-text); }
.actions { display: flex; align-items: center; justify-content: flex-end; gap: 10px; margin-top: 20px; padding-top: 16px; border-top: 1px solid var(--border); }
.btn { appearance: none; border-radius: 9px; padding: 9px 18px; font-size: 13.5px; font-weight: 600; cursor: pointer; border: 1px solid transparent; transition: background 0.15s, opacity 0.15s; }
.btn:disabled { opacity: 0.55; cursor: not-allowed; }
.btn-ghost { background: transparent; border-color: var(--border-strong); color: var(--text-secondary); }
.btn-ghost:hover:not(:disabled) { background: var(--surface-subtle); color: var(--text); }
.btn-primary { background: var(--accent); color: #ffffff; }
.btn-primary:hover:not(:disabled) { background: var(--accent-hover); }
.footer-note { margin-top: 14px; font-size: 12px; color: var(--text-muted); text-align: center; max-width: 560px; }
.hidden { display: none !important; }
.result-panel { text-align: left; }
.result-badge { display: inline-flex; align-items: center; gap: 6px; padding: 4px 10px; border-radius: 999px; font-size: 12px; font-weight: 600; background: var(--ok-soft); border: 1px solid var(--ok-border); color: var(--ok-text); margin-bottom: 12px; }
.result-badge.cancelled { background: var(--surface-subtle); border-color: var(--border-strong); color: var(--text-secondary); }
`

const formPageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>{{.Spec.Title}} · Make CLI 安全录入</title>
<style nonce="{{.Nonce}}">` + sharedCSS + `</style>
</head>
<body>
<div class="wrap">
  <main class="card">
    <div class="trust-bar">
      <div class="trust-left">
        <span class="trust-dot" aria-hidden="true"></span>
        <span>127.0.0.1 本机直连 · 一次性会话 · 密值不经过 AI 对话</span>
      </div>
      <div class="meta-pills">
        <span class="pill" title="请核对与终端一致的会话核对码">核对码 {{.VerificationCode}}</span>
        <span class="pill" id="countdown">--:--</span>
      </div>
    </div>
    {{if .Spec.ProdWarning}}
    <div class="prod-banner" role="alert">
      <span>⚠</span>
      <span>当前目标涉及生产环境（production / prod），提交前请再次核对下方应用与目标地址。</span>
    </div>
    {{end}}
    <div class="body">
      <section id="form-view">
        <h1>{{.Spec.Title}}</h1>
        {{if .Spec.Subtitle}}<p class="subtitle">{{.Spec.Subtitle}}</p>{{end}}
        {{if .Spec.Context}}
        <div class="ctx-box">
          <div class="ctx-title">本次操作上下文（请与终端核对）</div>
          <dl class="ctx-grid">
            {{range .Spec.Context}}
            <dt>{{.Label}}</dt>
            <dd{{if .Mono}} class="mono"{{end}}>{{.Value}}</dd>
            {{end}}
          </dl>
        </div>
        {{end}}
        <div id="err-box" class="alert error" role="alert"></div>
        <form id="secret-form" autocomplete="off" novalidate>
          {{range .Spec.Fields}}
          <div class="field">
            <div class="field-head">
              <label for="f-{{.Name}}">{{.Label}}{{if .Required}}<span class="req">*</span>{{end}}</label>
              {{if gt .MaxBytes 0}}<span class="counter" id="cnt-{{.Name}}">0 / {{.MaxBytes}} B</span>{{end}}
            </div>
            <div class="input-row">
              <input
                id="f-{{.Name}}"
                name="{{.Name}}"
                type="{{if .Secret}}password{{else}}text{{end}}"
                class="{{if not .Secret}}plain{{end}}"
                placeholder="{{.Placeholder}}"
                autocomplete="off"
                autocapitalize="off"
                autocorrect="off"
                spellcheck="false"
                data-label="{{.Label}}"
                data-required="{{if .Required}}1{{else}}0{{end}}"
                data-maxbytes="{{.MaxBytes}}"
              >
              {{if .Secret}}
              <button type="button" class="toggle-btn" data-toggle="f-{{.Name}}" aria-label="切换显示或隐藏">显示</button>
              {{end}}
            </div>
            {{if .HelpText}}<p class="help">{{.HelpText}}</p>{{end}}
          </div>
          {{end}}
          <div class="actions">
            <button type="button" id="cancel-btn" class="btn btn-ghost">取消录入</button>
            <button type="submit" id="submit-btn" class="btn btn-primary">{{.Spec.SubmitLabel}}</button>
          </div>
        </form>
      </section>

      <section id="result-view" class="result-panel hidden" aria-live="polite">
        <div id="result-badge" class="result-badge">已安全提交</div>
        <h1 id="result-title">操作已完成</h1>
        <p id="result-msg" class="subtitle">你可以安全关闭此标签页，返回终端或 AI 对话继续后续操作。</p>
        <div id="result-summary-wrap" class="ctx-box hidden">
          <div class="ctx-title">脱敏回执</div>
          <dl id="result-summary" class="ctx-grid"></dl>
        </div>
      </section>
    </div>
  </main>
  <p class="footer-note">提交后密钥直接经本机 Make CLI 加密发送至服务端，不会写入本地文件或出现在任何命令行历史与对话记录中。</p>
</div>
<script nonce="{{.Nonce}}">
(function () {
  const csrf = {{.CSRFToken}};
  const submitURL = {{.SubmitURL}};
  const cancelURL = {{.CancelURL}};
  const requireAny = {{.Spec.RequireAny}};
  let remaining = {{.RemainingSeconds}};
  let closed = false;

  const encoder = new TextEncoder();
  const form = document.getElementById("secret-form");
  const errBox = document.getElementById("err-box");
  const submitBtn = document.getElementById("submit-btn");
  const cancelBtn = document.getElementById("cancel-btn");
  const countdownEl = document.getElementById("countdown");
  const formView = document.getElementById("form-view");
  const resultView = document.getElementById("result-view");
  const resultBadge = document.getElementById("result-badge");
  const resultTitle = document.getElementById("result-title");
  const resultMsg = document.getElementById("result-msg");
  const resultSummaryWrap = document.getElementById("result-summary-wrap");
  const resultSummary = document.getElementById("result-summary");
  const inputs = Array.from(form.querySelectorAll("input[name]"));

  function showError(msg) {
    errBox.textContent = msg;
    errBox.classList.add("show");
  }
  function clearError() {
    errBox.textContent = "";
    errBox.classList.remove("show");
  }
  function clearInputs() {
    for (const el of inputs) { el.value = ""; }
  }
  function setBusy(busy) {
    submitBtn.disabled = busy || closed;
    cancelBtn.disabled = busy || closed;
    for (const el of inputs) { el.disabled = busy || closed; }
  }
  function showResult(badgeText, title, msg, summary, isCancelled) {
    closed = true;
    clearInputs();
    formView.classList.add("hidden");
    resultView.classList.remove("hidden");
    resultBadge.textContent = badgeText;
    if (isCancelled) { resultBadge.classList.add("cancelled"); }
    resultTitle.textContent = title || "操作已完成";
    resultMsg.textContent = msg || "你可以安全关闭此标签页，返回终端或 AI 对话继续后续操作。";
    if (Array.isArray(summary) && summary.length > 0) {
      resultSummary.textContent = "";
      for (const item of summary) {
        const dt = document.createElement("dt");
        dt.textContent = item.label || "";
        const dd = document.createElement("dd");
        dd.textContent = item.value || "";
        if (item.mono) { dd.className = "mono"; }
        resultSummary.appendChild(dt);
        resultSummary.appendChild(dd);
      }
      resultSummaryWrap.classList.remove("hidden");
    }
  }

  function updateCounter(el) {
    const maxB = Number(el.dataset.maxbytes || "0");
    if (maxB <= 0) return true;
    const n = encoder.encode(el.value).length;
    const cnt = document.getElementById("cnt-" + el.name);
    if (cnt) {
      cnt.textContent = n + " / " + maxB + " B";
      cnt.classList.toggle("over", n > maxB);
    }
    return n <= maxB;
  }

  for (const el of inputs) {
    el.addEventListener("input", () => {
      clearError();
      updateCounter(el);
    });
  }
  for (const btn of form.querySelectorAll("button[data-toggle]")) {
    btn.addEventListener("click", () => {
      const target = document.getElementById(btn.dataset.toggle);
      if (!target) return;
      const show = target.type === "password";
      target.type = show ? "text" : "password";
      btn.textContent = show ? "隐藏" : "显示";
    });
  }

  function renderClock() {
    const m = Math.floor(remaining / 60);
    const s = remaining % 60;
    countdownEl.textContent = "剩余 " + String(m).padStart(2, "0") + ":" + String(s).padStart(2, "0");
  }
  renderClock();
  const timer = setInterval(() => {
    if (closed) { clearInterval(timer); return; }
    remaining = Math.max(0, remaining - 1);
    renderClock();
    if (remaining === 0) {
      clearInterval(timer);
      closed = true;
      setBusy(true);
      showError("本次安全录入会话已超时关闭，请回到终端重新发起命令。");
    }
  }, 1000);

  cancelBtn.addEventListener("click", async () => {
    if (closed) return;
    clearError();
    setBusy(true);
    try {
      await fetch(cancelURL, {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
        body: "{}"
      });
    } catch (_) {}
    clearInterval(timer);
    showResult("已取消", "本次安全录入已取消", "本机一次性端口已关闭，未向服务端发送任何凭据。可以关闭此标签页。", [], true);
  });

  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    if (closed) return;
    clearError();
    const values = {};
    let filled = 0;
    for (const el of inputs) {
      if (!updateCounter(el)) {
        showError("字段「" + el.dataset.label + "」超出字节上限，请检查后再提交。");
        el.focus();
        return;
      }
      if (el.dataset.required === "1" && el.value === "") {
        showError("请填写「" + el.dataset.label + "」。");
        el.focus();
        return;
      }
      if (el.value !== "") {
        values[el.name] = el.value;
        filled++;
      }
    }
    if (requireAny && filled === 0) {
      showError("请至少填写一个需要更新的凭据字段。");
      return;
    }
    setBusy(true);
    const origText = submitBtn.textContent;
    submitBtn.textContent = "正在安全提交...";
    try {
      const resp = await fetch(submitURL, {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
        body: JSON.stringify({ values })
      });
      const data = await resp.json().catch(() => ({}));
      if (resp.ok && data.ok) {
        clearInterval(timer);
        const r = data.result || {};
        showResult("已安全提交", r.title || "凭据已安全保存", r.message || "本机一次性端口已自动关闭，你可以安全关闭此页面并返回终端 / AI 对话。", r.summary || [], false);
        return;
      }
      if (resp.status === 410 || data.code === "submit_failed" || data.code === "session_expired" || data.code === "session_closed" || data.code === "max_attempts_exceeded") {
        clearInterval(timer);
        closed = true;
        clearInputs();
        showError(data.message || "会话已结束，请返回终端查看详细状态。");
        submitBtn.textContent = origText;
        setBusy(true);
        return;
      }
      showError(data.message || "提交未通过校验，请检查后重试。");
      submitBtn.textContent = origText;
      setBusy(false);
    } catch (_) {
      showError("无法连接本机 CLI 会话（可能已超时或被终端中止）。");
      submitBtn.textContent = origText;
      setBusy(false);
    }
  });
})();
</script>
</body>
</html>`

const closedPageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>{{.Title}} · 会话已关闭</title>
<style nonce="{{.Nonce}}">` + sharedCSS + `</style>
</head>
<body>
<div class="wrap">
  <main class="card">
    <div class="body">
      <div class="result-badge cancelled">会话已关闭</div>
      <h1>{{.Title}}</h1>
      <p class="subtitle">{{.Reason}}</p>
    </div>
  </main>
</div>
</body>
</html>`
