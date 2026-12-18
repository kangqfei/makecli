package secureinput

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

var inlineScriptRe = regexp.MustCompile(`(?s)<script nonce="[^"]+">(.*?)</script>`)

// TestPageScriptDOMBehavior extracts the exact inline JavaScript rendered by renderFormPage
// and executes it in Node.js against a lightweight DOM harness covering multiline paste,
// space-preserving edge newline stripping, non-secret type restoration, eye-toggle state,
// cancel error handling (409/410/network/200), submit receipt, and absolute deadline drift.
func TestPageScriptDOMBehavior(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH; skipping page JS behavior tests")
	}

	var buf bytes.Buffer
	err = renderFormPage(&buf, formPageData{
		Nonce: "testnonce1234",
		Spec: SessionSpec{
			Title:       "新增保险箱凭据",
			Subtitle:    "测试账号与密码双框行为",
			Environment: "dev",
			Fields: []FieldSpec{
				{Name: "username", Label: "账号", Secret: false, Required: true, MaxBytes: 1024},
				{Name: "password", Label: "密码", Secret: true, Required: true, MaxBytes: 8192},
			},
			SubmitLabel: "保存至保险箱",
		},
		CSRFToken:        strings.Repeat("a", 64),
		VerificationCode: "K7P-4M9",
		SubmitURL:        "/s/tok/submit",
		CancelURL:        "/s/tok/cancel",
		RemainingSeconds: 120,
		RemainingMs:      120000,
		MaxAttempts:      5,
	})
	if err != nil {
		t.Fatalf("renderFormPage failed: %v", err)
	}
	htmlOut := buf.String()
	// R4 Major #3: native HTML form safety when JS is disabled or fails to initialize.
	for _, want := range []string{
		`<noscript>`,
		`<form id="secret-form" method="post" autocomplete="off" novalidate>`,
		`data-field="username"`,
		`data-field="password"`,
		`id="submit-btn" class="btn btn-primary" disabled`,
		`id="cancel-btn" class="btn btn-default" disabled`,
	} {
		if !strings.Contains(htmlOut, want) {
			t.Fatalf("rendered page missing no-JS safety contract %q", want)
		}
	}
	if regexp.MustCompile(`<input[^>]*\bname=`).MatchString(htmlOut) {
		t.Fatalf("rendered <input> must not declare HTML name attribute to prevent native GET/form serialization")
	}
	if strings.Contains(htmlOut, "--input stdin") {
		t.Fatalf("shared <noscript> notice must not recommend Vault-only --input stdin flag")
	}
	m := inlineScriptRe.FindStringSubmatch(htmlOut)
	if len(m) != 2 {
		t.Fatalf("failed to extract inline script from rendered page")
	}
	pageScriptJSON, _ := json.Marshal(m[1])

	harness := `
const assert = require("assert");
const vm = require("vm");
const pageScript = ` + string(pageScriptJSON) + `;

function makeClassList() {
  const set = new Set();
  return {
    add(...xs) { for (const x of xs) set.add(x); },
    remove(...xs) { for (const x of xs) set.delete(x); },
    contains(x) { return set.has(x); },
    toggle(x, force) {
      if (force === undefined) {
        if (set.has(x)) { set.delete(x); return false; }
        set.add(x); return true;
      }
      if (force) set.add(x); else set.delete(x);
      return Boolean(force);
    }
  };
}

function makeEl(tag, opts = {}) {
  const listeners = new Map();
  const children = [];
  const attrs = new Map();
  const el = {
    tagName: tag.toUpperCase(),
    id: opts.id || "",
    name: opts.name || "",
    type: opts.type || "",
    value: "",
    readOnly: false,
    disabled: Boolean(opts.disabled),
    selectionStart: 0,
    selectionEnd: 0,
    dataset: Object.assign({}, opts.dataset || {}),
    classList: makeClassList(),
    className: "",
    children,
    focused: false,
    _text: opts.text || "",
    get textContent() { return this._text; },
    set textContent(v) { this._text = String(v); children.length = 0; },
    appendChild(child) { children.push(child); return child; },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.get(k); },
    focus() { this.focused = true; },
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    async dispatch(type, ev = {}) {
      ev.preventDefault = ev.preventDefault || (() => { ev.defaultPrevented = true; });
      const list = listeners.get(type) || [];
      for (const fn of list) { await fn(ev); }
    },
    querySelector(sel) {
      if (sel.startsWith(".")) {
        const cls = sel.slice(1);
        return children.find(c => c.classList.contains(cls)) || null;
      }
      return null;
    },
    querySelectorAll(sel) {
      if (sel === "input[data-field]") return opts.inputs || [];
      if (sel === "button[data-toggle]") return opts.toggles || [];
      return [];
    }
  };
  if (opts.classes) { for (const c of opts.classes) el.classList.add(c); }
  return el;
}

function runScenario(fetchImpl) {
  let fakeNow = 1000000;
  let intervalFn = null;
  let intervalCleared = false;
  const docListeners = new Map();

  const userInput = makeEl("input", {
    id: "f-username", type: "text", disabled: true,
    dataset: { field: "username", label: "账号", secret: "0", required: "1", maxbytes: "1024", maxrunes: "0" }
  });
  const passInput = makeEl("input", {
    id: "f-password", type: "password", disabled: true,
    dataset: { field: "password", label: "密码", secret: "1", required: "1", maxbytes: "8192", maxrunes: "0" }
  });
  const eyeOff = makeEl("svg", { classes: ["icon-eye-off"] });
  const eyeOn = makeEl("svg", { classes: ["icon-eye-on", "hidden"] });
  const eyeBtn = makeEl("button", { id: "eye-password", disabled: true, dataset: { toggle: "password" } });
  eyeBtn.appendChild(eyeOff);
  eyeBtn.appendChild(eyeOn);

  const form = makeEl("form", { id: "secret-form", inputs: [userInput, passInput], toggles: [eyeBtn] });
  const byId = {
    "secret-form": form,
    "err-box": makeEl("div", { id: "err-box" }),
    "err-text": makeEl("span", { id: "err-text" }),
    "submit-btn": makeEl("button", { id: "submit-btn", disabled: true }),
    "submit-spinner": makeEl("span", { id: "submit-spinner", classes: ["hidden"] }),
    "submit-label": makeEl("span", { id: "submit-label", text: "保存至保险箱" }),
    "cancel-btn": makeEl("button", { id: "cancel-btn", disabled: true }),
    "countdown": makeEl("span", { id: "countdown" }),
    "countdown-text": makeEl("span", { id: "countdown-text" }),
    "form-view": makeEl("div", { id: "form-view" }),
    "result-view": makeEl("div", { id: "result-view", classes: ["hidden"] }),
    "result-icon": makeEl("div", { id: "result-icon" }),
    "icon-ok": makeEl("svg", { id: "icon-ok" }),
    "icon-cancel": makeEl("svg", { id: "icon-cancel", classes: ["hidden"] }),
    "result-title": makeEl("h1", { id: "result-title" }),
    "result-msg": makeEl("p", { id: "result-msg" }),
    "result-summary-wrap": makeEl("div", { id: "result-summary-wrap", classes: ["hidden"] }),
    "result-summary": makeEl("dl", { id: "result-summary" }),
    "f-username": userInput,
    "f-password": passInput,
    "eye-password": eyeBtn,
    "cnt-username": makeEl("span", { id: "cnt-username" }),
    "cnt-password": makeEl("span", { id: "cnt-password" }),
    "assist-username": makeEl("div", { id: "assist-username" }),
    "assist-password": makeEl("div", { id: "assist-password" }),
  };

  const FakeDate = { now: () => fakeNow };
  const sandbox = {
    Date: FakeDate,
    TextEncoder,
    Map,
    Array,
    Number,
    Boolean,
    String,
    Math,
    JSON,
    navigator: { clipboard: { writeText: async () => {} } },
    setInterval(fn) { intervalFn = fn; return 1; },
    clearInterval() { intervalCleared = true; },
    setTimeout(fn) { return 1; },
    fetch: fetchImpl,
    document: {
      getElementById(id) { return byId[id] || null; },
      createElement(tag) { return makeEl(tag); },
      addEventListener(type, fn) { docListeners.set(type, fn); }
    }
  };
  vm.runInNewContext(pageScript, sandbox);
  return {
    byId, userInput, passInput, eyeBtn, eyeOff, eyeOn, form,
    advanceMs(ms) { fakeNow += ms; if (intervalFn) intervalFn(); },
    triggerVisibility() { const fn = docListeners.get("visibilitychange"); if (fn) fn(); },
    isCleared: () => intervalCleared
  };
}

(async () => {
  // 1. M-11 + m-14: edge newline stripping MUST preserve spaces AND non-secret username MUST restore type="text".
  {
    let submittedPayload = null;
    const env = runScenario(async (url, opts) => {
      submittedPayload = JSON.parse(opts.body);
      return { ok: true, status: 200, json: async () => ({ ok: true, result: { title: "ok", summary: [{ label: "Connection ID", value: "vc2_0123456789abcdef0123456789abcdef", mono: true }] } }) };
    });

    // Paste multiline into plain username field: locks to password mask temporarily.
    await env.userInput.dispatch("paste", { clipboardData: { getData: () => " svc-user \r\n" } });
    assert.strictEqual(env.userInput.type, "password");
    assert.strictEqual(env.userInput.readOnly, true);

    const userAssist = env.byId["assist-username"];
    const stripBreaksBtn = userAssist.children.find(c => c.tagName === "BUTTON" && c.textContent === "去除首尾换行");
    assert.ok(stripBreaksBtn, "expected 去除首尾换行 button");
    await stripBreaksBtn.dispatch("click");
    // Must preserve surrounding spaces AND restore type="text" for non-secret field!
    assert.strictEqual(env.userInput.value, " svc-user ");
    assert.strictEqual(env.userInput.type, "text");
    assert.strictEqual(env.userInput.readOnly, false);
    assert.strictEqual(env.byId["cnt-username"].textContent, "10 / 1024 B");

    // Now user can explicitly click 去除首尾空白 if they wish.
    const trimSpaceBtn = userAssist.children.find(c => c.tagName === "BUTTON" && c.textContent === "去除首尾空白");
    assert.ok(trimSpaceBtn, "expected 去除首尾空白 button after newline strip");
    await trimSpaceBtn.dispatch("click");
    assert.strictEqual(env.userInput.value, "svc-user");
    assert.strictEqual(env.userInput.type, "text");

    // Secret field: reveal -> paste multiline -> strip newline -> stays revealed & preserves spaces!
    await env.eyeBtn.dispatch("click");
    assert.strictEqual(env.passInput.type, "text");
    await env.passInput.dispatch("paste", { clipboardData: { getData: () => " abc \r\n" } });
    assert.strictEqual(env.passInput.type, "password");
    const passStripBtn = env.byId["assist-password"].children.find(c => c.tagName === "BUTTON" && c.textContent === "去除首尾换行");
    assert.ok(passStripBtn, "expected 去除首尾换行 on password");
    await passStripBtn.dispatch("click");
    assert.strictEqual(env.passInput.value, " abc ");
    assert.strictEqual(env.passInput.type, "text", "secret field should restore previous revealed state");

    // Submit preserves exact " abc " spaces in payload and clears DOM afterward.
    await env.form.dispatch("submit");
    assert.deepStrictEqual(submittedPayload, { values: { username: "svc-user", password: " abc " } });
    assert.strictEqual(env.userInput.value, "");
    assert.strictEqual(env.passInput.value, "");
    assert.strictEqual(env.passInput.type, "password", "clearInputs resets secret field back to password");
    assert.strictEqual(env.byId["result-view"].classList.contains("hidden"), false);
  }

  // 2. M-04: Cancel returning HTTP 409 must NOT show cancelled success.
  {
    const env = runScenario(async () => ({
      ok: false, status: 409,
      json: async () => ({ ok: false, code: "submit_in_progress", message: "正在提交中，无法取消。" })
    }));
    await env.byId["cancel-btn"].dispatch("click");
    assert.strictEqual(env.byId["result-view"].classList.contains("hidden"), true, "409 cancel must not switch to cancelled result view");
    assert.ok(env.byId["err-text"].textContent.includes("无法取消"), "409 cancel must display server error");
  }

  // 3. M-04: Cancel returning HTTP 410 must close with error, NOT claim no secret sent.
  {
    const env = runScenario(async () => ({
      ok: false, status: 410,
      json: async () => ({ ok: false, code: "session_closed", message: "会话已结束。" })
    }));
    await env.byId["cancel-btn"].dispatch("click");
    assert.strictEqual(env.byId["result-view"].classList.contains("hidden"), true);
    assert.ok(env.byId["err-text"].textContent.includes("会话已结束"));
    assert.strictEqual(env.byId["submit-btn"].disabled, true);
  }

  // 4. R5/R6 Major #2: Cancel network failure, body stream interrupt, truncated JSON, array JSON, and ANY mismatched
  // status/code receipt (except strict 409 + submit_in_progress) MUST wipe revealed plaintext, restore password mask,
  // stop countdown, lock UI, include unknown-cancel guidance, and block re-submit.
  for (const tc of [
    { name: "cancel fetch network failure", impl: async () => { throw new Error("ECONNREFUSED"); } },
    { name: "cancel HTTP 200 body stream interrupt", impl: async () => ({ ok: true, status: 200, json: async () => { throw new Error("body reset"); } }) },
    { name: "cancel HTTP 200 truncated JSON", impl: async () => ({ ok: true, status: 200, json: async () => { throw new SyntaxError("Unexpected end of JSON"); } }) },
    { name: "cancel unrecognized HTTP 500", impl: async () => ({ ok: false, status: 500, json: async () => ({ ok: false, code: "internal" }) }) },
    { name: "cancel 409 empty object", impl: async () => ({ ok: false, status: 409, json: async () => ({}) }) },
    { name: "cancel 409 array JSON", impl: async () => ({ ok: false, status: 409, json: async () => ([]) }) },
    { name: "cancel 409 other code with message", impl: async () => ({ ok: false, status: 409, json: async () => ({ ok: false, code: "other_conflict", message: "冲突" }) }) },
    { name: "cancel 200 spoofed submit_in_progress", impl: async () => ({ ok: true, status: 200, json: async () => ({ ok: false, code: "submit_in_progress", message: "伪造" }) }) },
    { name: "cancel 500 spoofed submit_in_progress", impl: async () => ({ ok: false, status: 500, json: async () => ({ ok: false, code: "submit_in_progress", message: "伪造" }) }) },
  ]) {
    let calls = 0;
    const env = runScenario(async (...args) => {
      calls++;
      return tc.impl(...args);
    });
    env.userInput.value = "svc-user";
    await env.userInput.dispatch("input");
    env.passInput.value = "revealed-before-cancel";
    await env.passInput.dispatch("input");
    await env.eyeBtn.dispatch("click");
    assert.strictEqual(env.passInput.type, "text", tc.name + ": revealed before cancel");

    await env.byId["cancel-btn"].dispatch("click");
    assert.strictEqual(env.byId["result-view"].classList.contains("hidden"), true, tc.name + ": must not claim cancelled");
    assert.strictEqual(env.userInput.value, "", tc.name + ": username cleared");
    assert.strictEqual(env.passInput.value, "", tc.name + ": revealed password wiped");
    assert.strictEqual(env.passInput.type, "password", tc.name + ": password mask restored");
    assert.strictEqual(env.byId["submit-btn"].disabled, true, tc.name + ": submit locked");
    assert.strictEqual(env.byId["cancel-btn"].disabled, true, tc.name + ": cancel locked");
    assert.strictEqual(env.eyeBtn.disabled, true, tc.name + ": eye locked");
    assert.strictEqual(env.isCleared(), true, tc.name + ": countdown stopped");
    assert.ok(env.byId["err-text"].textContent.includes("取消结果未知"), tc.name + ": unknown cancel guidance");

    await env.form.dispatch("submit");
    assert.strictEqual(calls, 1, tc.name + ": blocked subsequent submit");
  }

  // 5. M-04: Cancel returning 200 ok+cancelled=true shows cancelled result view.
  {
    const env = runScenario(async () => ({
      ok: true, status: 200,
      json: async () => ({ ok: true, cancelled: true })
    }));
    await env.byId["cancel-btn"].dispatch("click");
    assert.strictEqual(env.byId["result-view"].classList.contains("hidden"), false);
    assert.strictEqual(env.byId["result-title"].textContent, "已取消本次安全录入");
  }

  // 6. m-15: Absolute deadline countdown handles background tab sleep accurately AND hides spinner when closed.
  {
    const env = runScenario(async () => ({ ok: true, status: 200, json: async () => ({ ok: true }) }));
    assert.strictEqual(env.byId["countdown-text"].textContent, "02:00");
    env.advanceMs(90000);
    assert.strictEqual(env.byId["countdown-text"].textContent, "00:30");
    assert.strictEqual(env.byId["countdown"].classList.contains("urgent"), true);
    env.advanceMs(35000);
    assert.strictEqual(env.byId["countdown-text"].textContent, "00:00");
    assert.strictEqual(env.byId["submit-btn"].disabled, true);
    assert.strictEqual(env.byId["submit-spinner"].classList.contains("hidden"), true, "timeout closed state must hide spinner");
    assert.ok(env.byId["err-text"].textContent.includes("已超时关闭"));
  }

  // 7. Submitting disables dynamic assist buttons & eye toggle; 504 submit_outcome_unknown closes without spinner.
  {
    let resolveFetch;
    const env = runScenario(() => new Promise(res => { resolveFetch = res; }));
    env.userInput.value = " svc ";
    await env.userInput.dispatch("input");
    env.passInput.value = "pw123";
    await env.passInput.dispatch("input");
    const trimBtn = env.byId["assist-username"].children.find(c => c.tagName === "BUTTON");
    assert.ok(trimBtn, "expected assist trim button");

    const submitPromise = env.form.dispatch("submit");
    assert.strictEqual(trimBtn.disabled, true, "assist button must be disabled while submitting");
    assert.strictEqual(env.eyeBtn.disabled, true, "eye button must be disabled while submitting");
    assert.strictEqual(env.byId["submit-spinner"].classList.contains("hidden"), false, "spinner shown while submitting");
    await trimBtn.dispatch("click");
    assert.strictEqual(env.userInput.value, " svc ", "assist click during submit must not mutate value");

    resolveFetch({
      ok: false, status: 504,
      json: async () => ({ ok: false, code: "submit_outcome_unknown", message: "提交过程中连接中断或超时" })
    });
    await submitPromise;
    assert.strictEqual(env.byId["submit-btn"].disabled, true);
    assert.strictEqual(env.byId["submit-spinner"].classList.contains("hidden"), true, "terminal 504 must hide spinner");
    assert.ok(env.byId["err-text"].textContent.includes("连接中断或超时"));
  }

  // 8. R3 Major #2: submit network disconnect (fetch rejects) MUST wipe revealed plaintext, restore password mask, hide spinner, and lock page closed.
  {
    const env = runScenario(async () => { throw new Error("ECONNRESET"); });
    env.userInput.value = " svc-acct ";
    await env.userInput.dispatch("input");
    env.passInput.value = "super-secret-revealed";
    await env.passInput.dispatch("input");
    await env.eyeBtn.dispatch("click");
    assert.strictEqual(env.passInput.type, "text", "password revealed before submit");

    await env.form.dispatch("submit");
    assert.strictEqual(env.userInput.value, "", "username cleared on submit disconnect");
    assert.strictEqual(env.passInput.value, "", "revealed password wiped on submit disconnect");
    assert.strictEqual(env.passInput.type, "password", "password field masked back to type=password");
    assert.strictEqual(env.byId["submit-btn"].disabled, true, "submit disabled on terminal disconnect");
    assert.strictEqual(env.byId["cancel-btn"].disabled, true, "cancel disabled on terminal disconnect");
    assert.strictEqual(env.eyeBtn.disabled, true, "eye toggle disabled on terminal disconnect");
    assert.strictEqual(env.byId["submit-spinner"].classList.contains("hidden"), true, "spinner hidden on terminal disconnect");
    assert.strictEqual(env.isCleared(), true, "countdown timer cleared on terminal disconnect");
    assert.ok(env.byId["err-text"].textContent.includes("远端是否已写入未知"), "error instructs checking terminal state");
  }

  // 9. R4 Major #1 & #3: script boot unlocks initially disabled controls; response body disconnect / truncated JSON on HTTP 200 & 400 wipes revealed password & blocks re-submit, while HTTP 422 validation_error stays retryable.
  for (const tc of [
    { name: "HTTP 200 body stream interrupted", resp: { ok: true, status: 200, json: async () => { throw new Error("body stream reset"); } } },
    { name: "HTTP 200 truncated JSON", resp: { ok: true, status: 200, json: async () => { throw new SyntaxError("Unexpected end of JSON input"); } } },
    { name: "HTTP 400 body read interrupted", resp: { ok: false, status: 400, json: async () => { throw new Error("ECONNRESET mid-body"); } } },
    { name: "HTTP 200 malformed non-object JSON", resp: { ok: true, status: 200, json: async () => null } },
  ]) {
    let fetchCalls = 0;
    const env = runScenario(async () => {
      fetchCalls++;
      return tc.resp;
    });
    // Script init MUST unlock inputs & buttons that started disabled in raw HTML.
    assert.strictEqual(env.userInput.disabled, false, tc.name + ": init unlocks username");
    assert.strictEqual(env.passInput.disabled, false, tc.name + ": init unlocks password");
    assert.strictEqual(env.byId["submit-btn"].disabled, false, tc.name + ": init unlocks submit");
    assert.strictEqual(env.byId["cancel-btn"].disabled, false, tc.name + ": init unlocks cancel");

    env.userInput.value = "svc-user";
    await env.userInput.dispatch("input");
    env.passInput.value = "revealed-secret-value";
    await env.passInput.dispatch("input");
    await env.eyeBtn.dispatch("click");
    assert.strictEqual(env.passInput.type, "text");

    await env.form.dispatch("submit");
    assert.strictEqual(env.userInput.value, "", tc.name + ": username cleared");
    assert.strictEqual(env.passInput.value, "", tc.name + ": revealed password wiped");
    assert.strictEqual(env.passInput.type, "password", tc.name + ": mask restored");
    assert.strictEqual(env.byId["submit-btn"].disabled, true, tc.name + ": submit locked");
    assert.strictEqual(env.byId["cancel-btn"].disabled, true, tc.name + ": cancel locked");
    assert.strictEqual(env.eyeBtn.disabled, true, tc.name + ": eye locked");
    assert.strictEqual(env.byId["submit-spinner"].classList.contains("hidden"), true, tc.name + ": spinner hidden");
    assert.strictEqual(env.isCleared(), true, tc.name + ": countdown stopped");
    assert.ok(env.byId["err-text"].textContent.includes("远端是否已写入未知"), tc.name + ": unknown outcome guidance");

    // Second submit event MUST NOT send another fetch.
    await env.form.dispatch("submit");
    assert.strictEqual(fetchCalls, 1, tc.name + ": blocked second submit");
  }

  // 10. Explicit HTTP 422 validation_error remains retryable without wiping user input.
  {
    let fetchCalls = 0;
    const env = runScenario(async () => {
      fetchCalls++;
      return { ok: false, status: 422, json: async () => ({ ok: false, code: "validation_error", message: "前缀不合法" }) };
    });
    env.userInput.value = "svc-user";
    await env.userInput.dispatch("input");
    env.passInput.value = "bad-val";
    await env.passInput.dispatch("input");
    await env.form.dispatch("submit");
    assert.strictEqual(env.passInput.value, "bad-val", "422 validation_error keeps value for correction");
    assert.strictEqual(env.byId["submit-btn"].disabled, false, "422 validation_error re-enables submit");
    assert.strictEqual(env.isCleared(), false, "422 validation_error keeps timer running");
    assert.strictEqual(fetchCalls, 1);
  }

  console.log("ALL_PAGE_JS_TESTS_PASSED");
})().catch(err => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", harness)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node JS verification failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "ALL_PAGE_JS_TESTS_PASSED") {
		t.Fatalf("unexpected node output: %s", string(out))
	}
}
