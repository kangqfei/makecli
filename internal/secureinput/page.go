/**
 * [INPUT]: 依赖 html/template、io，消费 session.go 的 SessionSpec 与 sessionState
 * [OUTPUT]: 包内提供 renderFormPage / renderClosedPage，渲染遵循智书企飞 MakeDesign V2 设计体系的本机一次性安全输入页
 * [POS]: internal/secureinput 的前端视图层：对齐智书企飞主色(#4E55FD/#3236E5)、画布(#F7F9FB)、表面(#FFFFFF/#F6F9FF)、圆角(6/8/12px)与官方品牌标；零外链、CSP Nonce 隔离、支持多行密钥粘贴保护与首尾空白检测，提交后清空 DOM 并展示脱敏回执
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
	RemainingMs      int64
	MaxAttempts      int
}

type closedPageData struct {
	Nonce  string
	Title  string
	Reason string
	Done   bool
}

var (
	formTmpl   = template.Must(template.New("secure_form").Parse(formPageHTML))
	closedTmpl = template.Must(template.New("secure_closed").Parse(closedPageHTML))
)

func renderFormPage(w io.Writer, data formPageData) error {
	return formTmpl.Execute(w, data)
}

func renderClosedPage(w io.Writer, nonce, title string, st sessionState) error {
	reason := "此一次性安全录入会话已失效或超时关闭，请返回终端重新发起命令。"
	done := false
	switch st {
	case stateDone:
		reason = "凭据已完成安全提交，该一次性本机端口已自动关闭。你可以关闭此标签页。"
		done = true
	case stateCancelled:
		reason = "本次安全录入已取消，本机临时端口已关闭，未向服务端发送任何凭据。"
	}
	return closedTmpl.Execute(w, closedPageData{
		Nonce:  nonce,
		Title:  title,
		Reason: reason,
		Done:   done,
	})
}

// 智书企飞官方品牌图形标（纯属性填充，不含内联 <style>，兼容严格 CSP style-src 'nonce-...'）。
const qfeiBrandLogoSVG = `<svg class="brand-mark" viewBox="0 0 512 512" fill="none" aria-hidden="true">
  <defs>
    <linearGradient id="qfei-grad-cyan" x1="362.3" y1="493.73" x2="362.3" y2="66.65" gradientUnits="userSpaceOnUse">
      <stop offset="0" stop-color="#00b1a9"/>
      <stop offset="0.8" stop-color="#00dbff"/>
    </linearGradient>
    <linearGradient id="qfei-grad-blue" x1="138.14" y1="467.05" x2="258.76" y2="16.91" gradientUnits="userSpaceOnUse">
      <stop offset="0" stop-color="#108afa"/>
      <stop offset="0.6" stop-color="#4E55FD"/>
    </linearGradient>
  </defs>
  <path fill="url(#qfei-grad-cyan)" d="M512,476.5c-20.32,11-43.6,17.23-68.32,17.23-13.64,0-26.86-1.91-39.36-5.45-22.24-6.32-42.3-17.85-58.75-33.19h-.01c-1.24-1.18-2.48-2.36-3.68-3.58-11.52-11.49-21.09-24.94-28.17-39.8-2.25-4.69-4.23-9.52-5.96-14.48-1.44-4.12-2.7-8.34-3.77-12.63-.01-.01-.01-.04-.01-.05-.04-.22-.09-.44-.14-.65-.3-1.38-.6-2.75-.94-4.12-.04-.22-.1-.42-.15-.64-4.63-18.9-13-36.34-24.28-51.49-16.56-22.23-39.38-39.53-65.85-49.25.71-.48,1.44-.95,2.16-1.4,22.22-14.07,48.55-22.19,76.8-22.19,10.34,0,20.42,1.08,30.13,3.16h.02c1.62.34,3.22.71,4.81,1.11,5.63-3.55,11-7.48,16.05-11.76.77-.66,1.51-1.29,2.2-1.9.57-.51,1.12-1,1.67-1.49,1.45-1.33,2.84-2.64,4.3-4.07,26.52-26.1,42.94-62.4,42.94-102.54,0-25.68-6.73-49.79-18.5-70.66,44.06,34.02,75.59,83.47,86.52,140.25,2.75,14.33,4.19,29.11,4.19,44.24,0,35.17-7.79,68.52-21.76,98.42-.33.7-.66,1.39-.99,2.11-.38.8-.77,1.59-1.15,2.37-.01.03-.03.06-.04.08-4.37,10.5-6.77,22.01-6.77,34.1,0,.32,0,.64.01.96.04.67.08,1.34.12,2.01-.01.06,0,.11,0,.16.01.57.04,1.14.07,1.71v.12c2.33,42.78,34.84,77.54,76.62,83.29"/>
  <path fill="url(#qfei-grad-blue)" d="M150.18,33.41h-.02C62.37,66.78,0,151.72,0,251.22c0,40.34,10.26,78.29,28.31,111.37,29.68,54.45,80.48,95.75,141.39,112.9,20.11,5.65,41.32,8.68,63.25,8.68,20.59,0,40.54-2.67,59.55-7.7,18.72-4.93,36.52-12.13,53.08-21.31-1.25-1.18-2.48-2.36-3.69-3.58-11.5-11.51-21.08-24.94-28.17-39.8-2.24-4.68-4.23-9.52-5.96-14.47-1.44-4.12-2.68-8.34-3.75-12.63-.01-.02-.01-.04-.01-.06-.05-.22-.11-.42-.15-.64-.34-1.37-.65-2.74-.94-4.12-.06-.21-.09-.42-.14-.64-4.63-18.9-13-36.34-24.28-51.49h-.01c-13.31,7.95-28.89,12.52-45.52,12.52-23.05,0-44.06-8.77-59.87-23.15-13.34-12.11-22.97-28.23-27.03-46.45-1.4-6.26-2.14-12.77-2.14-19.44,0-5.07.43-10.04,1.25-14.89,7.08-42.07,43.68-74.14,87.78-74.14,49.16,0,89.03,39.86,89.03,89.03,0,2.3-.08,4.57-.26,6.84,1.61.34,3.22.71,4.81,1.11,5.63-3.55,11-7.48,16.05-11.77.77-.65,1.51-1.29,2.2-1.9.57-.49,1.13-.99,1.68-1.49,1.45-1.33,2.83-2.64,4.3-4.07,26.52-26.11,42.94-62.4,42.94-102.55,0-25.68-6.73-49.79-18.51-70.66-39.35-30.38-88.69-48.46-142.24-48.46-29.15,0-57.05,5.35-82.77,15.13"/>
</svg>`

const sharedCSS = `
:root {
  --brand-primary: #4E55FD;
  --brand-primary-strong: #3236E5;
  --brand-gradient: linear-gradient(135deg, #3236E5 0%, #4E55FD 100%);
  --brand-soft: rgba(78, 85, 253, 0.08);
  --brand-focus-ring: rgba(78, 85, 253, 0.14);

  --surface-canvas: #F7F9FB;
  --surface-section: #F2F4F6;
  --surface-rail: #F6F9FF;
  --surface-card: #FFFFFF;

  --text-primary: #191C1E;
  --text-secondary: rgba(25, 28, 30, 0.72);
  --text-muted: rgba(25, 28, 30, 0.56);
  --text-inverse: #FFFFFF;

  --border-shell: #E2E6EC;
  --border-subtle: rgba(198, 196, 217, 0.42);
  --border-ghost: rgba(198, 196, 217, 0.24);
  --border-input: #D5D9E2;

  --feedback-success: #1F9D55;
  --feedback-success-bg: #F1FBF5;
  --feedback-success-border: #BFE8CE;
  --feedback-warning: #B7791F;
  --feedback-warning-bg: #FFFBEB;
  --feedback-warning-border: #F5DFA6;
  --feedback-error: #C53030;
  --feedback-error-bg: #FFF5F5;
  --feedback-error-border: #F5C2C2;

  --radius-sm: 4px;
  --radius-md: 6px;
  --radius-lg: 8px;
  --radius-shell: 12px;

  --shadow-shell: 0 12px 36px rgba(25, 28, 30, 0.055), 0 1px 2px rgba(25, 28, 30, 0.04);

  --font-display: "Manrope", "PingFang SC", "Microsoft YaHei", -apple-system, BlinkMacSystemFont, "Helvetica Neue", Arial, sans-serif;
  --font-body: "PingFang SC", "Microsoft YaHei", -apple-system, BlinkMacSystemFont, "Helvetica Neue", Arial, sans-serif;
  --font-mono: ui-monospace, "SF Mono", SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace;
}

* { box-sizing: border-box; }
html, body {
  margin: 0;
  padding: 0;
  min-height: 100%;
  background: var(--surface-canvas);
  color: var(--text-primary);
  font-family: var(--font-body);
  font-size: 14px;
  line-height: 1.6;
  -webkit-font-smoothing: antialiased;
  -moz-osx-font-smoothing: grayscale;
}

body {
  display: flex;
  flex-direction: column;
  min-height: 100vh;
  background-image: radial-gradient(720px 380px at 14% 0%, rgba(78, 85, 253, 0.05), transparent 72%);
}

/* 顶部极简品牌导航栏（对齐 Make Console 56px 顶栏） */
.topbar {
  height: 56px;
  padding: 0 24px;
  background: var(--surface-card);
  border-bottom: 1px solid var(--border-ghost);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  flex-shrink: 0;
}
.topbar-brand {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}
.brand-mark {
  width: 22px;
  height: 22px;
  flex-shrink: 0;
}
.brand-name {
  font-family: var(--font-display);
  font-size: 15px;
  font-weight: 700;
  color: var(--text-primary);
  letter-spacing: -0.01em;
  white-space: nowrap;
}
.brand-make {
  color: var(--brand-primary);
  margin-left: 4px;
}
.topbar-divider {
  width: 1px;
  height: 14px;
  background: var(--border-shell);
  flex-shrink: 0;
}
.topbar-subtitle {
  font-size: 13px;
  color: var(--text-muted);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.topbar-right {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  flex-shrink: 0;
}
.env-tag {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  height: 24px;
  padding: 0 9px;
  border-radius: var(--radius-sm);
  font-size: 12px;
  font-weight: 500;
  background: var(--surface-section);
  color: var(--text-secondary);
  font-family: var(--font-mono);
}
.env-tag.prod {
  background: var(--feedback-warning-bg);
  color: var(--feedback-warning);
  border: 1px solid var(--feedback-warning-border);
}
.timer-badge {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  height: 24px;
  padding: 0 9px;
  border-radius: var(--radius-sm);
  background: var(--surface-section);
  color: var(--text-secondary);
  font-family: var(--font-mono);
  font-size: 12px;
  font-variant-numeric: tabular-nums;
}
.timer-badge.urgent {
  background: var(--feedback-warning-bg);
  color: var(--feedback-warning);
}
.timer-badge svg {
  width: 13px;
  height: 13px;
  flex-shrink: 0;
}

/* 主舞台与双栏安全壳体（对齐 org-fe 居中壳体比例） */
.stage {
  flex: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  padding: 32px 20px 40px;
}
.shell {
  width: 100%;
  max-width: 840px;
  background: var(--surface-card);
  border: 1px solid var(--border-shell);
  border-radius: var(--radius-shell);
  box-shadow: var(--shadow-shell);
  display: grid;
  grid-template-columns: 312px minmax(0, 1fr);
  overflow: hidden;
}
.shell.single {
  max-width: 520px;
  grid-template-columns: 1fr;
}

/* 左栏：信任锚点 + 操作上下文 */
.rail {
  background: var(--surface-rail);
  border-right: 1px solid var(--border-shell);
  padding: 28px 24px;
  display: flex;
  flex-direction: column;
  gap: 20px;
}
.verify-card {
  background: var(--surface-card);
  border: 1px solid var(--border-shell);
  border-radius: var(--radius-lg);
  padding: 14px 16px;
}
.verify-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 8px;
}
.verify-label {
  font-size: 12px;
  font-weight: 500;
  color: var(--text-muted);
}
.local-chip {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  font-size: 11px;
  font-weight: 500;
  color: var(--brand-primary);
  background: var(--brand-soft);
  padding: 1px 7px;
  border-radius: var(--radius-sm);
  font-family: var(--font-mono);
}
.verify-code {
  font-family: var(--font-mono);
  font-size: 22px;
  font-weight: 700;
  letter-spacing: 0.12em;
  color: var(--text-primary);
  line-height: 1.25;
  font-variant-numeric: tabular-nums;
}
.verify-hint {
  margin: 6px 0 0;
  font-size: 12px;
  color: var(--text-muted);
  line-height: 1.5;
}

.ctx-section-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--text-secondary);
  margin: 0 0 10px;
}
.ctx-list {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.ctx-item {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.ctx-item dt {
  font-size: 11.5px;
  color: var(--text-muted);
  line-height: 1.4;
}
.ctx-item dd {
  margin: 0;
  font-size: 13px;
  color: var(--text-primary);
  font-weight: 500;
  line-height: 1.45;
  word-break: break-all;
}
.mono { font-family: var(--font-mono); }

.guarantees {
  margin: auto 0 0;
  padding: 16px 0 0;
  border-top: 1px solid var(--border-ghost);
  list-style: none;
  display: flex;
  flex-direction: column;
  gap: 9px;
}
.guarantees li {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  font-size: 12px;
  color: var(--text-secondary);
  line-height: 1.45;
}
.guarantees svg {
  width: 14px;
  height: 14px;
  color: var(--brand-primary);
  flex-shrink: 0;
  margin-top: 2px;
}

/* 右栏：主操作区 */
.panel {
  padding: 32px 36px 28px;
  display: flex;
  flex-direction: column;
  min-width: 0;
}
.panel-header {
  margin-bottom: 22px;
}
.panel-header h1 {
  margin: 0;
  font-family: var(--font-display);
  font-size: 20px;
  font-weight: 600;
  line-height: 1.4;
  color: var(--text-primary);
  letter-spacing: -0.01em;
}
.panel-subtitle {
  margin: 6px 0 0;
  font-size: 13px;
  color: var(--text-secondary);
  line-height: 1.6;
}

/* 生产警示条（Ant Alert 风格） */
.notice {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 10px 14px;
  border-radius: var(--radius-md);
  font-size: 13px;
  line-height: 1.55;
  margin-bottom: 20px;
}
.notice svg {
  width: 16px;
  height: 16px;
  flex-shrink: 0;
  margin-top: 2px;
}
.notice.warning {
  background: var(--feedback-warning-bg);
  border: 1px solid var(--feedback-warning-border);
  color: var(--feedback-warning);
}
.notice.error {
  display: none;
  background: var(--feedback-error-bg);
  border: 1px solid var(--feedback-error-border);
  color: var(--feedback-error);
}
.notice.error.show {
  display: flex;
}

/* 表单与控件（严格对齐 Ant Design + MakeDesign V2） */
.field {
  margin-bottom: 18px;
}
.field-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 10px;
  margin-bottom: 6px;
}
.field label {
  font-size: 13.5px;
  font-weight: 500;
  color: var(--text-primary);
}
.req {
  color: var(--feedback-error);
  margin-left: 3px;
}
.counter {
  font-family: var(--font-mono);
  font-size: 11.5px;
  color: var(--text-muted);
  font-variant-numeric: tabular-nums;
}
.counter.over {
  color: var(--feedback-error);
  font-weight: 600;
}
.input-wrap {
  position: relative;
  display: flex;
  align-items: center;
}
.input-wrap input {
  width: 100%;
  height: 40px;
  padding: 0 40px 0 12px;
  border: 1px solid var(--border-input);
  border-radius: var(--radius-md);
  background: var(--surface-card);
  color: var(--text-primary);
  font-family: var(--font-mono);
  font-size: 13.5px;
  outline: none;
  transition: border-color 150ms ease, box-shadow 150ms ease, background-color 150ms ease;
}
.input-wrap input.plain {
  padding-right: 12px;
  font-family: var(--font-body);
}
.input-wrap input::placeholder {
  color: rgba(25, 28, 30, 0.36);
  font-family: var(--font-body);
}
.input-wrap input:hover:not(:disabled) {
  border-color: var(--brand-primary);
}
.input-wrap input:focus {
  border-color: var(--brand-primary);
  box-shadow: 0 0 0 3px var(--brand-focus-ring);
}
.input-wrap input:disabled {
  background: var(--surface-section);
  color: var(--text-muted);
  cursor: not-allowed;
}
.input-wrap input.multiline-locked {
  background: var(--surface-section);
  letter-spacing: 0.14em;
  color: var(--text-secondary);
}
.eye-btn {
  position: absolute;
  right: 4px;
  width: 32px;
  height: 32px;
  padding: 0;
  border: 0;
  border-radius: var(--radius-sm);
  background: transparent;
  color: var(--text-muted);
  display: inline-flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
  transition: color 150ms ease, background-color 150ms ease;
}
.eye-btn:hover:not(:disabled) {
  color: var(--text-primary);
  background: var(--surface-section);
}
.eye-btn svg {
  width: 16px;
  height: 16px;
}
.eye-btn.hidden-eye {
  visibility: hidden;
  pointer-events: none;
}

.field-assist {
  display: none;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  margin-top: 6px;
  padding: 6px 10px;
  border-radius: var(--radius-sm);
  background: var(--surface-section);
  font-size: 12px;
  color: var(--text-secondary);
}
.field-assist.show {
  display: flex;
}
.link-btn {
  appearance: none;
  border: 0;
  padding: 0;
  background: transparent;
  color: var(--brand-primary);
  font-size: 12px;
  font-weight: 500;
  cursor: pointer;
}
.link-btn:hover {
  color: var(--brand-primary-strong);
  text-decoration: underline;
}
.help {
  margin: 6px 0 0;
  font-size: 12px;
  color: var(--text-muted);
  line-height: 1.5;
}

/* 底部操作栏 */
.actions {
  margin-top: auto;
  padding-top: 22px;
  border-top: 1px solid var(--border-ghost);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}
.shortcut-hint {
  font-size: 12px;
  color: var(--text-muted);
}
.action-group {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  margin-left: auto;
}
.btn {
  appearance: none;
  height: 36px;
  padding: 0 18px;
  border-radius: var(--radius-md);
  font-family: var(--font-body);
  font-size: 14px;
  font-weight: 600;
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 8px;
  transition: background 150ms ease, border-color 150ms ease, color 150ms ease, opacity 150ms ease;
}
.btn:disabled {
  opacity: 0.56;
  cursor: not-allowed;
}
.btn-default {
  background: var(--surface-card);
  border: 1px solid var(--border-input);
  color: var(--text-primary);
  font-weight: 500;
}
.btn-default:hover:not(:disabled) {
  border-color: var(--brand-primary);
  color: var(--brand-primary);
}
.btn-primary {
  background: var(--brand-gradient);
  border: 1px solid transparent;
  color: var(--text-inverse);
}
.btn-primary:hover:not(:disabled) {
  filter: brightness(1.06);
}
.spinner {
  width: 14px;
  height: 14px;
  border: 2px solid rgba(255, 255, 255, 0.35);
  border-top-color: #FFFFFF;
  border-radius: 50%;
  animation: spin 0.7s linear infinite;
}
@keyframes spin {
  to { transform: rotate(360deg); }
}

/* 成功 / 取消 / 关闭状态视图 */
.result-view {
  padding: 8px 0 4px;
}
.result-icon {
  width: 44px;
  height: 44px;
  border-radius: 50%;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  margin-bottom: 16px;
  background: var(--feedback-success-bg);
  color: var(--feedback-success);
  border: 1px solid var(--feedback-success-border);
}
.result-icon.neutral {
  background: var(--surface-section);
  color: var(--text-secondary);
  border-color: var(--border-shell);
}
.result-icon svg {
  width: 22px;
  height: 22px;
}
.result-title {
  margin: 0;
  font-family: var(--font-display);
  font-size: 20px;
  font-weight: 600;
  color: var(--text-primary);
}
.result-desc {
  margin: 8px 0 0;
  font-size: 13.5px;
  color: var(--text-secondary);
  line-height: 1.65;
}
.receipt-card {
  margin-top: 20px;
  border: 1px solid var(--border-shell);
  border-radius: var(--radius-lg);
  overflow: hidden;
}
.receipt-head {
  padding: 10px 14px;
  background: var(--surface-section);
  border-bottom: 1px solid var(--border-ghost);
  font-size: 12px;
  font-weight: 600;
  color: var(--text-secondary);
}
.receipt-grid {
  margin: 0;
  padding: 12px 14px;
  display: grid;
  grid-template-columns: auto minmax(0, 1fr);
  gap: 8px 16px;
}
.receipt-grid dt {
  font-size: 12.5px;
  color: var(--text-muted);
  white-space: nowrap;
}
.receipt-grid dd {
  margin: 0;
  font-size: 13px;
  color: var(--text-primary);
  word-break: break-all;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.copy-btn {
  appearance: none;
  border: 1px solid var(--border-shell);
  background: var(--surface-card);
  color: var(--text-secondary);
  border-radius: var(--radius-sm);
  padding: 2px 8px;
  font-size: 11.5px;
  cursor: pointer;
  flex-shrink: 0;
}
.copy-btn:hover {
  border-color: var(--brand-primary);
  color: var(--brand-primary);
}

.page-footer {
  margin-top: 18px;
  font-size: 12px;
  color: var(--text-muted);
  text-align: center;
}

.hidden { display: none !important; }

@media (max-width: 760px) {
  .topbar { padding: 0 16px; }
  .topbar-divider, .topbar-subtitle { display: none; }
  .stage { padding: 16px 14px 28px; justify-content: flex-start; }
  .shell { grid-template-columns: 1fr; }
  .rail { border-right: 0; border-bottom: 1px solid var(--border-shell); padding: 20px 18px; gap: 16px; }
  .panel { padding: 24px 18px 20px; }
  .shortcut-hint { display: none; }
}
`

const formPageHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>{{.Spec.Title}} · 智书企飞 Make</title>
<style nonce="{{.Nonce}}">` + sharedCSS + `</style>
</head>
<body>
<header class="topbar">
  <div class="topbar-brand">
    ` + qfeiBrandLogoSVG + `
    <span class="brand-name">智书企飞<span class="brand-make">Make</span></span>
    <span class="topbar-divider" aria-hidden="true"></span>
    <span class="topbar-subtitle">本机安全凭据录入</span>
  </div>
  <div class="topbar-right">
    {{if .Spec.Environment}}
    <span class="env-tag{{if .Spec.ProdWarning}} prod{{end}}">{{.Spec.Environment}}</span>
    {{end}}
    <span class="timer-badge" id="countdown" title="超时后本机临时端口将自动销毁">
      <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true">
        <circle cx="8" cy="8" r="6"/>
        <path d="M8 4.8V8l2.2 1.4" stroke-linecap="round" stroke-linejoin="round"/>
      </svg>
      <span id="countdown-text">--:--</span>
    </span>
  </div>
</header>

<main class="stage">
  <div class="shell">
    <aside class="rail" aria-label="安全核对与操作上下文">
      <div class="verify-card">
        <div class="verify-head">
          <span class="verify-label">会话核对码</span>
          <span class="local-chip">127.0.0.1</span>
        </div>
        <div class="verify-code">{{.VerificationCode}}</div>
        <p class="verify-hint">提交前请核对终端显示的核对码一致，确认本次请求来自你的本机 Make CLI。</p>
      </div>

      {{if .Spec.Context}}
      <div>
        <div class="ctx-section-title">目标上下文</div>
        <dl class="ctx-list">
          {{range .Spec.Context}}
          <div class="ctx-item">
            <dt>{{.Label}}</dt>
            <dd{{if .Mono}} class="mono"{{end}}>{{.Value}}</dd>
          </div>
          {{end}}
        </dl>
      </div>
      {{end}}

      <ul class="guarantees">
        <li>
          <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true">
            <path d="M8 1.8 13 3.8v3.9c0 3.2-2.1 5.6-5 6.5-2.9-.9-5-3.3-5-6.5V3.8L8 1.8Z" stroke-linejoin="round"/>
            <path d="M5.7 8.1 7.2 9.6l3.2-3.3" stroke-linecap="round" stroke-linejoin="round"/>
          </svg>
          <span>密值经本机直达 Make 服务端，不进入 AI 对话与命令行历史</span>
        </li>
        <li>
          <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true">
            <rect x="3" y="7" width="10" height="7" rx="1.5"/>
            <path d="M5.5 7V5.2a2.5 2.5 0 0 1 5 0V7" stroke-linecap="round"/>
          </svg>
          <span>一次性随机端口会话，提交、取消或超时后立即关闭监听并清除表单与请求缓冲</span>
        </li>
      </ul>
    </aside>

    <section class="panel">
      <div id="form-view">
        <div class="panel-header">
          <h1>{{.Spec.Title}}</h1>
          {{if .Spec.Subtitle}}<p class="panel-subtitle">{{.Spec.Subtitle}}</p>{{end}}
        </div>

        {{if .Spec.ProdWarning}}
        <div class="notice warning" role="alert">
          <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true">
            <path d="M8 2.2 14.2 13H1.8L8 2.2Z" stroke-linejoin="round"/>
            <path d="M8 6.2v3.3" stroke-linecap="round"/>
            <circle cx="8" cy="11.4" r="0.6" fill="currentColor" stroke="none"/>
          </svg>
          <span>当前目标涉及生产环境（production / prod），提交前请再次核对左侧应用标识与目标地址。</span>
        </div>
        {{end}}

        <div id="err-box" class="notice error" role="alert">
          <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true">
            <circle cx="8" cy="8" r="6.2"/>
            <path d="M8 4.8v3.6" stroke-linecap="round"/>
            <circle cx="8" cy="11.1" r="0.65" fill="currentColor" stroke="none"/>
          </svg>
          <span id="err-text"></span>
        </div>

        <noscript>
          <div class="notice error show" role="alert">
            <span>本页面需要启用 JavaScript 以通过本机同源安全通道提交密值；脚本未加载时表单保持禁用，请在当前浏览器启用 JavaScript 后重试，或返回终端查看命令说明。</span>
          </div>
        </noscript>

        <form id="secret-form" method="post" autocomplete="off" novalidate>
          {{range .Spec.Fields}}
          <div class="field" data-field-wrap="{{.Name}}">
            <div class="field-head">
              <label for="f-{{.Name}}">{{.Label}}{{if .Required}}<span class="req">*</span>{{end}}</label>
              {{if gt .MaxBytes 0}}<span class="counter" id="cnt-{{.Name}}">0 / {{.MaxBytes}} B</span>{{else if gt .MaxRunes 0}}<span class="counter" id="cnt-{{.Name}}">0 / {{.MaxRunes}} 字</span>{{end}}
            </div>
            <div class="input-wrap">
              <input
                id="f-{{.Name}}"
                type="{{if .Secret}}password{{else}}text{{end}}"
                class="{{if not .Secret}}plain{{end}}"
                placeholder="{{.Placeholder}}"
                autocomplete="off"
                autocapitalize="off"
                autocorrect="off"
                spellcheck="false"
                disabled
                data-field="{{.Name}}"
                data-label="{{.Label}}"
                data-secret="{{if .Secret}}1{{else}}0{{end}}"
                data-required="{{if .Required}}1{{else}}0{{end}}"
                data-maxbytes="{{.MaxBytes}}"
                data-maxrunes="{{.MaxRunes}}"
              >
              {{if .Secret}}
              <button type="button" class="eye-btn" id="eye-{{.Name}}" data-toggle="{{.Name}}" tabindex="-1" aria-label="显示输入内容" title="显示" disabled>
                <svg class="icon-eye-off" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4" aria-hidden="true">
                  <path d="M2.2 2.2 13.8 13.8" stroke-linecap="round"/>
                  <path d="M6.6 6.7a1.9 1.9 0 0 0 2.7 2.7" stroke-linecap="round"/>
                  <path d="M3.7 4.6C2.4 5.6 1.6 7 1.3 8c1.1 2.7 3.7 4.5 6.7 4.5 1.1 0 2.2-.2 3.1-.7M6.3 3.7c.5-.1 1.1-.2 1.7-.2 3 0 5.6 1.8 6.7 4.5-.4 1-.9 1.8-1.6 2.5" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
                <svg class="icon-eye-on hidden" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4" aria-hidden="true">
                  <path d="M1.3 8c1.1-2.7 3.7-4.5 6.7-4.5S13.6 5.3 14.7 8c-1.1 2.7-3.7 4.5-6.7 4.5S2.4 10.7 1.3 8Z" stroke-linejoin="round"/>
                  <circle cx="8" cy="8" r="2"/>
                </svg>
              </button>
              {{end}}
            </div>
            <div class="field-assist" id="assist-{{.Name}}"></div>
            {{if .HelpText}}<p class="help">{{.HelpText}}</p>{{end}}
          </div>
          {{end}}

          <div class="actions">
            <span class="shortcut-hint">按 Enter 或点击右侧按钮提交</span>
            <div class="action-group">
              <button type="button" id="cancel-btn" class="btn btn-default" disabled>取消</button>
              <button type="submit" id="submit-btn" class="btn btn-primary" disabled>
                <span class="spinner hidden" id="submit-spinner" aria-hidden="true"></span>
                <span id="submit-label">{{.Spec.SubmitLabel}}</span>
              </button>
            </div>
          </div>
        </form>
      </div>

      <div id="result-view" class="result-view hidden" aria-live="polite">
        <div id="result-icon" class="result-icon">
          <svg id="icon-ok" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
            <path d="M5 12.5 9.5 17 19 7.5" stroke-linecap="round" stroke-linejoin="round"/>
          </svg>
          <svg id="icon-cancel" class="hidden" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
            <path d="M6 6 18 18M18 6 6 18" stroke-linecap="round"/>
          </svg>
        </div>
        <h1 id="result-title" class="result-title">操作已完成</h1>
        <p id="result-msg" class="result-desc">你可以安全关闭此标签页，返回终端或 AI 对话继续后续操作。</p>
        <div id="result-summary-wrap" class="receipt-card hidden">
          <div class="receipt-head">脱敏操作回执</div>
          <dl id="result-summary" class="receipt-grid"></dl>
        </div>
      </div>
    </section>
  </div>
  <footer class="page-footer">智书企飞 Make CLI · 仅限当前设备 127.0.0.1 回环访问，不依赖外部网络资源</footer>
</main>

<script nonce="{{.Nonce}}">
(function () {
  const csrf = {{.CSRFToken}};
  const submitURL = {{.SubmitURL}};
  const cancelURL = {{.CancelURL}};
  const requireAny = {{.Spec.RequireAny}};
  const initialRemainingMs = {{.RemainingMs}};
  const deadlineMs = Date.now() + Math.max(0, initialRemainingMs);
  let closed = false;
  let submitting = false;

  const MASK = "••••••••••••";
  const LINE_BREAK = /[\r\n]/;
  const EDGE_LINE_BREAKS = /^[\r\n]+|[\r\n]+$/g;
  const encoder = new TextEncoder();

  const form = document.getElementById("secret-form");
  const errBox = document.getElementById("err-box");
  const errText = document.getElementById("err-text");
  const submitBtn = document.getElementById("submit-btn");
  const submitSpinner = document.getElementById("submit-spinner");
  const submitLabel = document.getElementById("submit-label");
  const cancelBtn = document.getElementById("cancel-btn");
  const countdownBadge = document.getElementById("countdown");
  const countdownText = document.getElementById("countdown-text");
  const formView = document.getElementById("form-view");
  const resultView = document.getElementById("result-view");
  const resultIcon = document.getElementById("result-icon");
  const iconOk = document.getElementById("icon-ok");
  const iconCancel = document.getElementById("icon-cancel");
  const resultTitle = document.getElementById("result-title");
  const resultMsg = document.getElementById("result-msg");
  const resultSummaryWrap = document.getElementById("result-summary-wrap");
  const resultSummary = document.getElementById("result-summary");
  const inputs = Array.from(form.querySelectorAll("input[data-field]"));
  const origSubmitText = submitLabel.textContent;

  function fieldKey(el) {
    return el.dataset.field || "";
  }

  // 对多行粘贴内容（如私钥）保留原始值，避免 <input type="password"> 丢弃换行；
  // 同时记录每个字段的显隐状态，确保离开多行状态时准确恢复原始类型与显隐按钮。
  const rawValues = new Map();
  const revealedState = new Map();
  for (const el of inputs) {
    const key = fieldKey(el);
    rawValues.set(key, "");
    revealedState.set(key, false);
  }

  function getFieldValue(el) {
    return rawValues.get(fieldKey(el)) || "";
  }

  function stripEdgeLineBreaks(val) {
    return val.replace(EDGE_LINE_BREAKS, "");
  }

  function syncEyeButton(el) {
    const key = fieldKey(el);
    const isSecret = el.dataset.secret === "1";
    const shown = isSecret && Boolean(revealedState.get(key));
    el.type = isSecret ? (shown ? "text" : "password") : "text";
    const eye = document.getElementById("eye-" + key);
    if (!eye) return;
    eye.setAttribute("aria-label", shown ? "隐藏输入内容" : "显示输入内容");
    eye.setAttribute("title", shown ? "隐藏" : "显示");
    const eyeOff = eye.querySelector(".icon-eye-off");
    const eyeOn = eye.querySelector(".icon-eye-on");
    if (eyeOff) eyeOff.classList.toggle("hidden", shown);
    if (eyeOn) eyeOn.classList.toggle("hidden", !shown);
  }

  function showError(msg) {
    errText.textContent = msg;
    errBox.classList.add("show");
  }
  function clearError() {
    errText.textContent = "";
    errBox.classList.remove("show");
  }
  function clearInputs() {
    for (const el of inputs) {
      const key = fieldKey(el);
      rawValues.set(key, "");
      revealedState.set(key, false);
      el.value = "";
      el.readOnly = false;
      el.classList.remove("multiline-locked");
      syncEyeButton(el);
      const eye = document.getElementById("eye-" + key);
      if (eye) { eye.classList.remove("hidden-eye"); }
      const assist = document.getElementById("assist-" + key);
      if (assist) { assist.textContent = ""; assist.classList.remove("show"); }
      updateCounter(el);
    }
  }
  function setInteractiveDisabled(disabled) {
    submitBtn.disabled = disabled;
    cancelBtn.disabled = disabled;
    for (const el of inputs) { el.disabled = disabled; }
    for (const btn of form.querySelectorAll("button[data-toggle]")) { btn.disabled = disabled; }
    for (const el of inputs) {
      const assist = document.getElementById("assist-" + fieldKey(el));
      if (assist && Array.isArray(assist.children)) {
        for (const child of assist.children) {
          if (child.tagName === "BUTTON") { child.disabled = disabled; }
        }
      } else if (assist && typeof assist.querySelectorAll === "function") {
        for (const child of assist.querySelectorAll("button")) { child.disabled = disabled; }
      }
    }
  }
  function setSubmitting(active) {
    submitting = active;
    submitSpinner.classList.toggle("hidden", !active);
    setInteractiveDisabled(active || closed);
  }
  function setClosedState() {
    closed = true;
    submitting = false;
    submitSpinner.classList.add("hidden");
    submitLabel.textContent = origSubmitText;
    setInteractiveDisabled(true);
  }

  function updateCounter(el) {
    const val = getFieldValue(el);
    const maxB = Number(el.dataset.maxbytes || "0");
    const maxR = Number(el.dataset.maxrunes || "0");
    const cnt = document.getElementById("cnt-" + fieldKey(el));
    let ok = true;
    if (maxB > 0) {
      const n = encoder.encode(val).length;
      if (cnt) {
        cnt.textContent = n + " / " + maxB + " B";
        cnt.classList.toggle("over", n > maxB);
      }
      if (n > maxB) ok = false;
    } else if (maxR > 0) {
      const n = Array.from(val).length;
      if (cnt) {
        cnt.textContent = n + " / " + maxR + " 字";
        cnt.classList.toggle("over", n > maxR);
      }
      if (n > maxR) ok = false;
    }
    if (maxB > 0 && maxR > 0 && Array.from(val).length > maxR) {
      ok = false;
      if (cnt) cnt.classList.add("over");
    }
    return ok;
  }

  function syncFieldUI(el) {
    const key = fieldKey(el);
    const val = getFieldValue(el);
    const isMultiline = LINE_BREAK.test(val);
    const noEdgeBreaks = stripEdgeLineBreaks(val);
    const edgeBreakOnly = isMultiline && noEdgeBreaks.length > 0 && !LINE_BREAK.test(noEdgeBreaks);
    const trimmed = val.trim();
    const hasEdgeWhitespace = !isMultiline && Boolean(trimmed) && trimmed !== val;
    const eye = document.getElementById("eye-" + key);
    const assist = document.getElementById("assist-" + key);

    if (isMultiline) {
      el.type = "password";
      el.value = MASK;
      el.readOnly = true;
      el.classList.add("multiline-locked");
      if (eye) { eye.classList.add("hidden-eye"); }
    } else {
      el.readOnly = false;
      el.classList.remove("multiline-locked");
      syncEyeButton(el);
      if (el.value !== val) { el.value = val; }
      if (eye) { eye.classList.remove("hidden-eye"); }
    }

    if (assist) {
      assist.textContent = "";
      if (isMultiline) {
        const bytes = encoder.encode(val).length;
        const msg = document.createElement("span");
        msg.textContent = edgeBreakOnly
          ? "检测到首尾换行符，可仅去除首尾换行后按单行编辑"
          : "已保留多行内容（" + bytes + " B），可重新粘贴替换";
        assist.appendChild(msg);
        if (edgeBreakOnly) {
          const trimBreaksBtn = document.createElement("button");
          trimBreaksBtn.type = "button";
          trimBreaksBtn.className = "link-btn";
          trimBreaksBtn.textContent = "去除首尾换行";
          trimBreaksBtn.disabled = submitting || closed;
          trimBreaksBtn.addEventListener("click", () => {
            if (submitting || closed) return;
            rawValues.set(key, noEdgeBreaks);
            syncFieldUI(el);
            el.focus();
          });
          assist.appendChild(trimBreaksBtn);
          if (Boolean(trimmed) && trimmed !== noEdgeBreaks) {
            const trimAllBtn = document.createElement("button");
            trimAllBtn.type = "button";
            trimAllBtn.className = "link-btn";
            trimAllBtn.textContent = "去除首尾空白";
            trimAllBtn.disabled = submitting || closed;
            trimAllBtn.addEventListener("click", () => {
              if (submitting || closed) return;
              rawValues.set(key, trimmed);
              syncFieldUI(el);
              el.focus();
            });
            assist.appendChild(trimAllBtn);
          }
        }
        const clrBtn = document.createElement("button");
        clrBtn.type = "button";
        clrBtn.className = "link-btn";
        clrBtn.textContent = "清空";
        clrBtn.disabled = submitting || closed;
        clrBtn.addEventListener("click", () => {
          if (submitting || closed) return;
          rawValues.set(key, "");
          syncFieldUI(el);
          el.focus();
        });
        assist.appendChild(clrBtn);
        assist.classList.add("show");
      } else if (hasEdgeWhitespace) {
        const msg = document.createElement("span");
        msg.textContent = "检测到内容首尾包含空格";
        const trimBtn = document.createElement("button");
        trimBtn.type = "button";
        trimBtn.className = "link-btn";
        trimBtn.textContent = "去除首尾空白";
        trimBtn.disabled = submitting || closed;
        trimBtn.addEventListener("click", () => {
          if (submitting || closed) return;
          rawValues.set(key, trimmed);
          syncFieldUI(el);
          el.focus();
        });
        assist.appendChild(msg);
        assist.appendChild(trimBtn);
        assist.classList.add("show");
      } else {
        assist.classList.remove("show");
      }
    }
    return updateCounter(el);
  }

  for (const el of inputs) {
    const key = fieldKey(el);
    el.addEventListener("input", () => {
      clearError();
      if (!el.readOnly) {
        rawValues.set(key, el.value);
        syncFieldUI(el);
      }
    });
    el.addEventListener("paste", (ev) => {
      const text = ev.clipboardData ? ev.clipboardData.getData("text/plain") : "";
      if (!text) return;
      const cur = getFieldValue(el);
      const curMulti = LINE_BREAK.test(cur);
      if (!curMulti && !LINE_BREAK.test(text)) return;
      ev.preventDefault();
      clearError();
      if (curMulti) {
        rawValues.set(key, text);
      } else {
        const start = el.selectionStart ?? cur.length;
        const end = el.selectionEnd ?? start;
        rawValues.set(key, cur.slice(0, start) + text + cur.slice(end));
      }
      syncFieldUI(el);
    });
  }

  for (const btn of form.querySelectorAll("button[data-toggle]")) {
    btn.addEventListener("mousedown", (ev) => ev.preventDefault());
    btn.addEventListener("click", () => {
      if (submitting || closed) return;
      const name = btn.dataset.toggle;
      const target = document.getElementById("f-" + name);
      if (!target || target.readOnly) return;
      revealedState.set(name, !revealedState.get(name));
      syncEyeButton(target);
    });
  }

  function showResult(title, msg, summary, isCancelled) {
    closed = true;
    clearInputs();
    formView.classList.add("hidden");
    resultView.classList.remove("hidden");
    resultIcon.classList.toggle("neutral", Boolean(isCancelled));
    iconOk.classList.toggle("hidden", Boolean(isCancelled));
    iconCancel.classList.toggle("hidden", !isCancelled);
    resultTitle.textContent = title || "操作已完成";
    resultMsg.textContent = msg || "你可以安全关闭此标签页，返回终端或 AI 对话继续后续操作。";
    if (Array.isArray(summary) && summary.length > 0) {
      resultSummary.textContent = "";
      for (const item of summary) {
        const dt = document.createElement("dt");
        dt.textContent = item.label || "";
        const dd = document.createElement("dd");
        const valSpan = document.createElement("span");
        valSpan.textContent = item.value || "";
        if (item.mono) { valSpan.className = "mono"; }
        dd.appendChild(valSpan);
        if (item.mono && item.value && item.value.startsWith("vc2_")) {
          const cp = document.createElement("button");
          cp.type = "button";
          cp.className = "copy-btn";
          cp.textContent = "复制";
          cp.addEventListener("click", async () => {
            try {
              await navigator.clipboard.writeText(item.value);
              cp.textContent = "已复制";
              setTimeout(() => { cp.textContent = "复制"; }, 1600);
            } catch (_) {}
          });
          dd.appendChild(cp);
        }
        resultSummary.appendChild(dt);
        resultSummary.appendChild(dd);
      }
      resultSummaryWrap.classList.remove("hidden");
    }
  }

  function remainingSecondsNow() {
    return Math.max(0, Math.ceil((deadlineMs - Date.now()) / 1000));
  }

  function renderClock() {
    const rem = remainingSecondsNow();
    const m = Math.floor(rem / 60);
    const s = rem % 60;
    countdownText.textContent = String(m).padStart(2, "0") + ":" + String(s).padStart(2, "0");
    countdownBadge.classList.toggle("urgent", rem <= 60);
    if (rem === 0 && !closed) {
      clearInterval(timer);
      clearInputs();
      setClosedState();
      showError("本次安全录入会话已超时关闭，请返回终端核对状态或重新发起命令。");
    }
  }
  const timer = setInterval(() => {
    if (closed) { clearInterval(timer); return; }
    renderClock();
  }, 500);
  renderClock();
  if (typeof document.addEventListener === "function") {
    document.addEventListener("visibilitychange", () => {
      if (!closed) { renderClock(); }
    });
  }

  cancelBtn.addEventListener("click", async () => {
    if (closed || submitting) return;
    clearError();
    setInteractiveDisabled(true);
    try {
      const resp = await fetch(cancelURL, {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
        body: "{}"
      });
      let data;
      try {
        data = await resp.json();
      } catch (_) {
        clearInterval(timer);
        clearInputs();
        setClosedState();
        showError("读取取消响应时连接中断或响应不完整，取消结果未知；页面已清除输入并关闭，请返回终端核对最终状态。");
        return;
      }
      if (!data || typeof data !== "object" || Array.isArray(data)) {
        clearInterval(timer);
        clearInputs();
        setClosedState();
        showError("取消响应格式无效，取消结果未知；页面已清除输入并关闭，请返回终端核对最终状态。");
        return;
      }
      if (resp.ok && data.ok === true && data.cancelled === true) {
        clearInterval(timer);
        showResult("已取消本次安全录入", "本机一次性端口已自动关闭，未向服务端发送任何凭据。可以关闭此标签页。", [], true);
        return;
      }
      if (resp.status === 409 && data.code === "submit_in_progress") {
        showError(data.message || "提交正在处理中，无法取消，请等待完成并以终端最终结果为准。");
        setInteractiveDisabled(submitting || closed);
        return;
      }
      clearInterval(timer);
      clearInputs();
      setClosedState();
      const detail = typeof data.message === "string" && data.message.trim() ? data.message.trim() + " " : "";
      showError(detail + "取消结果未知；页面已清除输入并关闭，请返回终端核对最终状态。");
    } catch (_) {
      clearInterval(timer);
      clearInputs();
      setClosedState();
      showError("无法连接本机 CLI 会话，取消结果未知；页面已清除输入并关闭，请返回终端核对最终状态。");
    }
  });

  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    if (closed || submitting) return;
    clearError();
    const values = {};
    let filled = 0;
    for (const el of inputs) {
      const val = getFieldValue(el);
      if (!updateCounter(el)) {
        showError("字段「" + el.dataset.label + "」超出长度上限，请检查后再提交。");
        el.focus();
        return;
      }
      if (el.dataset.required === "1" && val === "") {
        showError("请填写「" + el.dataset.label + "」。");
        el.focus();
        return;
      }
      if (val !== "") {
        values[fieldKey(el)] = val;
        filled++;
      }
    }
    if (requireAny && filled === 0) {
      showError("请至少填写一个需要更新的凭据字段。");
      return;
    }
    setSubmitting(true);
    submitLabel.textContent = "正在加密提交...";
    try {
      const resp = await fetch(submitURL, {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
        body: JSON.stringify({ values })
      });
      let data;
      try {
        data = await resp.json();
      } catch (_) {
        clearInterval(timer);
        clearInputs();
        setClosedState();
        showError("读取本机 CLI 响应时连接中断或响应不完整，远端是否已写入未知；页面已清除输入并关闭，请返回终端核对最终状态后再决定是否重试。");
        return;
      }
      if (!data || typeof data !== "object" || Array.isArray(data)) {
        clearInterval(timer);
        clearInputs();
        setClosedState();
        showError("本机 CLI 响应格式无效，远端是否已写入未知；页面已清除输入并关闭，请返回终端核对最终状态后再决定是否重试。");
        return;
      }
      if (resp.ok && data.ok === true) {
        clearInterval(timer);
        setSubmitting(false);
        const r = data.result || {};
        showResult(
          r.title || "凭据已安全保存",
          r.message || "本机一次性端口已自动关闭，你可以关闭此页面并返回终端或 AI 对话。",
          r.summary || [],
          false
        );
        return;
      }
      if (resp.status === 422 && data.code === "validation_error") {
        showError(data.message || "提交未通过校验，请检查后重试。");
        submitLabel.textContent = origSubmitText;
        setSubmitting(false);
        return;
      }
      clearInterval(timer);
      clearInputs();
      setClosedState();
      showError(data.message || "会话已结束或提交结果未知，请返回终端核对最终状态。");
    } catch (_) {
      clearInterval(timer);
      clearInputs();
      setClosedState();
      showError("提交过程中与本机 CLI 会话断开连接，远端是否已写入未知；页面已清除输入并关闭，请返回终端核对最终状态后再决定是否重试。");
    }
  });

  // 仅在提交监听器和安全控制全部就绪且会话未关闭后开放表单交互。
  if (!closed) {
    setInteractiveDisabled(false);
    if (inputs.length > 0) { inputs[0].focus(); }
  }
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
<title>{{.Title}} · 智书企飞 Make</title>
<style nonce="{{.Nonce}}">` + sharedCSS + `</style>
</head>
<body>
<header class="topbar">
  <div class="topbar-brand">
    ` + qfeiBrandLogoSVG + `
    <span class="brand-name">智书企飞<span class="brand-make">Make</span></span>
    <span class="topbar-divider" aria-hidden="true"></span>
    <span class="topbar-subtitle">本机安全凭据录入</span>
  </div>
</header>
<main class="stage">
  <div class="shell single">
    <section class="panel">
      <div class="result-view">
        <div class="result-icon{{if not .Done}} neutral{{end}}">
          {{if .Done}}
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
            <path d="M5 12.5 9.5 17 19 7.5" stroke-linecap="round" stroke-linejoin="round"/>
          </svg>
          {{else}}
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
            <circle cx="12" cy="12" r="9"/>
            <path d="M12 8v4.5" stroke-linecap="round"/>
            <circle cx="12" cy="15.8" r="0.8" fill="currentColor" stroke="none"/>
          </svg>
          {{end}}
        </div>
        <h1 class="result-title">{{.Title}}</h1>
        <p class="result-desc">{{.Reason}}</p>
      </div>
    </section>
  </div>
  <footer class="page-footer">智书企飞 Make CLI · 一次性本机安全会话</footer>
</main>
</body>
</html>`
