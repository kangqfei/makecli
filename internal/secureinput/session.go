/**
 * [INPUT]: 依赖标准库 crypto/rand、crypto/subtle、encoding/json、errors、fmt、io、math、net、net/http、strings、sync、time、unicode/utf8
 * [OUTPUT]: 对外提供 SessionSpec / FieldSpec / ContextItem / SubmitResult / SubmitHandler / SessionResult / Run / DefaultTimeout / ErrCancelled / ErrTimedOut / ErrSubmitOutcomeUnknown / ValidationError
 * [POS]: internal/secureinput 的核心安全会话引擎——仅监听 127.0.0.1 随机端口，强制 Host/Origin/Sec-Fetch-Site/双随机令牌(session+CSRF)/CSP nonce/One-Shot 状态机；每会话独立 sync.Mutex 仅保护状态与重试计数、不跨网络 I/O；请求上下文经 BaseContext 继承会话超时与中断；密值不落盘、不入命令行参数/日志/对话，提交完成后立即关闭监听并显式清零可控字节缓冲与表单映射
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package secureinput

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	// DefaultTimeout 是一次性安全输入会话的默认过期时长。
	DefaultTimeout = 5 * time.Minute

	maxSubmitBodyBytes    = 64 << 10
	maxSubmitAttempts     = 5
	gracefulCloseDelay    = 250 * time.Millisecond
	inFlightShutdownGrace = 2 * time.Second
)

// serverWriteTimeout 必须严格大于 submitHandlerTimeout（以及远端 30s HTTP Client 超时），
// 确保远端超时触发后本机仍有充足时间向浏览器完整写出 504 submit_outcome_unknown 响应。
var (
	submitHandlerTimeout = 35 * time.Second
	serverWriteTimeout   = 45 * time.Second
)

// ErrCancelled 表示用户在网页或终端主动取消了本次安全录入。
var ErrCancelled = errors.New("secure input cancelled by user")

// ErrTimedOut 表示安全录入会话在超时前未完成提交。
var ErrTimedOut = errors.New("secure input session timed out")

// ErrSubmitOutcomeUnknown 表示提交已发往远端期间会话被中断或超时，CLI 无法确认远端是否已落库。
var ErrSubmitOutcomeUnknown = errors.New("secure input interrupted while submission was in flight; verify current state in target environment")

// AmbiguousOutcomeError 可由 API 传输层或调用方错误实现，显式标记请求已进入响应读取或回执校验阶段但结果未知。
type AmbiguousOutcomeError interface {
	error
	AmbiguousSubmitOutcome() bool
}

// DefiniteOutcomeError 可由 API 结构化业务错误实现，显式标记服务端已明确拒绝提交，防止被传输错误兜底误判。
type DefiniteOutcomeError interface {
	error
	DefiniteSubmitOutcome() bool
}

// onSubmitBeforeGuardTestHook 仅用于单元测试在完成读体与字段校验后、进入提交前取消守卫前同步暂停；生产环境恒为 nil。
var onSubmitBeforeGuardTestHook func()

var http2StreamErrPattern = regexp.MustCompile(`(?i)(?:^|:\s)stream error: stream id \d+;`)

// ValidationError 表示提交回调返回了可由用户在当前页面修正的输入错误（不得回显密值）。
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

// FieldSpec 描述安全输入页中的一个录入字段。
type FieldSpec struct {
	Name        string // 提交 JSON 的键名，仅允许 ASCII 标识符
	Label       string // 页面展示标签
	Placeholder string // 输入占位提示
	HelpText    string // 字段说明
	Secret      bool   // true 时渲染密码框并附带本地显示/隐藏切换
	Required    bool   // true 时禁止留空
	MaxBytes    int    // UTF-8 字节上限（<=0 表示不设自定义上限，仍受 64KiB 请求体保护）
	MaxRunes    int    // Unicode 字符上限（<=0 表示不设字符上限；用于对齐 OpenAPI maxLength）
}

// ContextItem 描述顶部操作摘要卡片中的一条上下文核对信息。
type ContextItem struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Mono  bool   `json:"mono,omitempty"`
}

// SessionSpec 定义一次 127.0.0.1 一次性安全输入页的完整元数据。
type SessionSpec struct {
	Title       string        // 主标题，例如「新增保险箱凭据」
	Subtitle    string        // 副标题说明
	Environment string        // 环境标识：dev / test / production（生产环境触发高警示样式）
	ProdWarning bool          // 是否显示生产环境警示横幅（如 context=production 或 appRole=prod）
	Context     []ContextItem // 操作上下文核对信息（环境、应用、目标地址、引用名等）
	Fields      []FieldSpec   // 表单字段列表
	SubmitLabel string        // 提交按钮文案，默认「加密提交」
	Timeout     time.Duration // 会话超时时间，<=0 时回退 DefaultTimeout
	RequireAny  bool          // true 时允许各字段单独选填，但至少填写一个字段（用于多选更新如飞书凭据）
}

// SubmitResult 是提交回调成功后返回给安全输入页展示的脱敏回执（绝不含密值）。
type SubmitResult struct {
	Title   string        `json:"title"`
	Message string        `json:"message,omitempty"`
	Summary []ContextItem `json:"summary,omitempty"`
}

// SubmitHandler 在本机进程内直接消费用户提交的密值并调用后端 API。
// 返回 *ValidationError 时允许用户在当前页面修正并重试（不超过 maxSubmitAttempts）；
// 返回其他错误则立即终止会话并向页面展示脱敏错误。
type SubmitHandler func(ctx context.Context, values map[string]string) (SubmitResult, error)

// SessionReady 在本机回环监听就绪后触发，供调用方打印提示和打开浏览器。
type SessionReady func(info SessionInfo)

// SessionInfo 描述已就绪的一次性本机安全会话（不含 CSRF Token，仅暴露一次性入口 URL 与核对码）。
type SessionInfo struct {
	URL              string
	VerificationCode string
	ExpiresAt        time.Time
}

type sessionState uint8

const (
	stateOpen sessionState = iota
	stateSubmitting
	stateDone
	stateCancelled
	stateFailed
)

type outcome struct {
	result SubmitResult
	err    error
}

type session struct {
	spec       SessionSpec
	host       string
	origin     string
	token      string
	csrf       string
	verifyCode string
	expiresAt  time.Time
	runCtx     context.Context
	onSubmit   SubmitHandler

	// mu 仅保护单个一次性会话的 state、attempts 与 submitStarted 转换，绝不持锁执行任何网络 I/O（已获人工评审授权）。
	mu            sync.Mutex
	state         sessionState
	attempts      int
	submitStarted bool
	doneOnce      sync.Once
	doneCh        chan outcome
}

// Run 启动仅监听 127.0.0.1 随机端口的一次性安全输入会话，等待用户提交、取消或超时后自动关闭监听。
func Run(ctx context.Context, spec SessionSpec, onReady SessionReady, onSubmit SubmitHandler) (SubmitResult, error) {
	if err := validateSpec(spec); err != nil {
		return SubmitResult{}, err
	}
	if onSubmit == nil {
		return SubmitResult{}, fmt.Errorf("secure input requires a submit handler")
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if spec.SubmitLabel == "" {
		spec.SubmitLabel = "安全提交"
	}

	token, err := randomHex(32)
	if err != nil {
		return SubmitResult{}, fmt.Errorf("generate session token: %w", err)
	}
	csrf, err := randomHex(32)
	if err != nil {
		return SubmitResult{}, fmt.Errorf("generate csrf token: %w", err)
	}
	verifyCode, err := randomVerifyCode()
	if err != nil {
		return SubmitResult{}, fmt.Errorf("generate verification code: %w", err)
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return SubmitResult{}, fmt.Errorf("listen on 127.0.0.1: %w", err)
	}
	host := listener.Addr().String()

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	expiresAt := time.Now().Add(timeout)
	s := &session{
		spec:       spec,
		host:       host,
		origin:     "http://" + host,
		token:      token,
		csrf:       csrf,
		verifyCode: verifyCode,
		expiresAt:  expiresAt,
		runCtx:     runCtx,
		onSubmit:   onSubmit,
		doneCh:     make(chan outcome, 1),
	}

	server := &http.Server{
		Handler:           http.HandlerFunc(s.serveHTTP),
		BaseContext:       func(net.Listener) context.Context { return runCtx },
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      serverWriteTimeout,
		IdleTimeout:       30 * time.Second,
	}

	serveErrCh := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrCh <- err
		}
	}()

	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), inFlightShutdownGrace)
		defer shutCancel()
		if shutErr := server.Shutdown(shutCtx); shutErr != nil {
			_ = server.Close()
		}
	}()

	if onReady != nil {
		onReady(SessionInfo{
			URL:              fmt.Sprintf("http://%s/s/%s", host, token),
			VerificationCode: verifyCode,
			ExpiresAt:        expiresAt,
		})
	}

	select {
	case out := <-s.doneCh:
		if out.err == nil {
			// 留出极短窗口让已写入响应体的字节刷新到浏览器，随后 defer 执行 Shutdown。
			time.Sleep(gracefulCloseDelay)
			return out.result, nil
		}
		var valErr *ValidationError
		if errors.As(out.err, &valErr) && runCtx.Err() != nil {
			return SubmitResult{}, sessionTerminateErr(ctx, runCtx)
		}
		if isAmbiguousSubmitError(out.err) || errors.Is(out.err, ErrSubmitOutcomeUnknown) {
			if runCtx.Err() != nil {
				termErr := sessionTerminateErr(ctx, runCtx)
				if !errors.Is(out.err, termErr) {
					if errors.Is(out.err, ErrSubmitOutcomeUnknown) {
						return SubmitResult{}, fmt.Errorf("%w: %w", out.err, termErr)
					}
					return SubmitResult{}, fmt.Errorf("%w: %w", ErrSubmitOutcomeUnknown, termErr)
				}
			}
			if !errors.Is(out.err, ErrSubmitOutcomeUnknown) {
				return SubmitResult{}, fmt.Errorf("%w: %w", ErrSubmitOutcomeUnknown, out.err)
			}
			time.Sleep(gracefulCloseDelay)
			return SubmitResult{}, out.err
		}
		time.Sleep(gracefulCloseDelay)
		return out.result, out.err
	case err := <-serveErrCh:
		return SubmitResult{}, fmt.Errorf("secure input server failed: %w", err)
	case <-runCtx.Done():
		s.mu.Lock()
		st := s.state
		inFlightOrSubmitted := s.submitStarted
		if st == stateOpen {
			s.state = stateFailed
		}
		s.mu.Unlock()
		termErr := sessionTerminateErr(ctx, runCtx)
		if st == stateCancelled {
			return SubmitResult{}, ErrCancelled
		}
		if !inFlightOrSubmitted {
			return SubmitResult{}, termErr
		}
		// 已有提交调用 onSubmit：优先收敛 doneCh，避免 select 调度竞态丢失已提交结果或误报取消。
		grace := time.NewTimer(inFlightShutdownGrace)
		defer grace.Stop()
		select {
		case out := <-s.doneCh:
			if out.err == nil {
				time.Sleep(gracefulCloseDelay)
				return out.result, nil
			}
			var valErr *ValidationError
			if errors.As(out.err, &valErr) {
				return SubmitResult{}, termErr
			}
			if errors.Is(out.err, ErrSubmitOutcomeUnknown) {
				if errors.Is(out.err, termErr) {
					return SubmitResult{}, out.err
				}
				return SubmitResult{}, fmt.Errorf("%w: %w", out.err, termErr)
			}
			if isAmbiguousSubmitError(out.err) {
				return SubmitResult{}, fmt.Errorf("%w: %w", ErrSubmitOutcomeUnknown, termErr)
			}
			return SubmitResult{}, out.err
		case <-grace.C:
			return SubmitResult{}, fmt.Errorf("%w: %w", ErrSubmitOutcomeUnknown, termErr)
		}
	}
}

// IsAmbiguousSubmitError 判断一次写操作错误是否属于无法确认远端是否已落库的在途/网关/畸形回执异常。
func IsAmbiguousSubmitError(err error) bool {
	return isAmbiguousSubmitError(err)
}

func isAmbiguousSubmitError(err error) bool {
	if err == nil {
		return false
	}
	// 1. 传输层显式标记（响应正文读取中断、HTTP/2 流重置、成功状态码但回执不完整等）直接判定为结果未知。
	var ambig AmbiguousOutcomeError
	if errors.As(err, &ambig) && ambig.AmbiguousSubmitOutcome() {
		return true
	}
	// 2. 服务端已返回明确结构化业务错误或 4xx 拒绝，绝不被后续传输兜底规则误判为结果未知。
	var definite DefiniteOutcomeError
	if errors.As(err, &definite) && definite.DefiniteSubmitOutcome() {
		return false
	}
	// 3. 优先排除请求尚未发出前的建连/DNS/TLS 握手/HTTP2 发包前失败（含 dial 阶段 ECONNREFUSED / ECONNRESET / timeout）。
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Op == "dial" {
			return false
		}
		if opErr.Op == "read" || opErr.Op == "write" {
			return true
		}
	}
	if isDefinitePreSendText(err.Error()) {
		return false
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil && isDefinitePreSendText(urlErr.Err.Error()) {
		return false
	}
	// 4. 其余在途上下文中止、EOF、连接关闭、连接重置或读写超时均视为结果未知。
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// 5. 严格兜底识别未被 API 层包装的 Go net/http HTTP/2 流重置或传输断连错误，避免匹配任意业务文案子串。
	if urlErr != nil && urlErr.Err != nil {
		if isAmbiguousHTTP2Text(urlErr.Err.Error()) {
			return true
		}
	}
	return isAmbiguousHTTP2Text(err.Error())
}

func isDefinitePreSendText(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"tls handshake timeout",
		"http2: client conn could not be established",
		"http2: request header list larger than peer's advertised limit",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func isAmbiguousHTTP2Text(msg string) bool {
	if http2StreamErrPattern.MatchString(msg) {
		return true
	}
	lower := strings.ToLower(msg)
	if strings.HasPrefix(lower, "http2:") || strings.Contains(lower, ": http2:") {
		return true
	}
	for _, needle := range []string{
		"connection reset by peer",
		"broken pipe",
		"server closed idle connection",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func sessionTerminateErr(parentCtx, runCtx context.Context) error {
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return ErrCancelled
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return ErrTimedOut
	}
	return runCtx.Err()
}

func validateSpec(spec SessionSpec) error {
	if strings.TrimSpace(spec.Title) == "" {
		return fmt.Errorf("secure input title is required")
	}
	if len(spec.Fields) == 0 {
		return fmt.Errorf("secure input requires at least one field")
	}
	seen := make(map[string]bool, len(spec.Fields))
	for _, f := range spec.Fields {
		if f.Name == "" || seen[f.Name] {
			return fmt.Errorf("invalid or duplicate secure input field %q", f.Name)
		}
		seen[f.Name] = true
	}
	return nil
}

func (s *session) finish(out outcome) {
	s.doneOnce.Do(func() {
		s.doneCh <- out
	})
}

func (s *session) serveHTTP(w http.ResponseWriter, r *http.Request) {
	nonce, err := randomHex(16)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeSecurityHeaders(w, nonce)

	// 1. 仅允许本机回环客户端访问。
	if !isLoopbackRemote(r.RemoteAddr) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// 2. 严格校验 Host 头，防御 DNS Rebinding。
	if !constantEqual(r.Host, s.host) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}

	basePath := "/s/" + s.token
	switch {
	case r.Method == http.MethodGet && constantEqual(r.URL.Path, basePath):
		s.handlePage(w, nonce)
	case r.Method == http.MethodPost && constantEqual(r.URL.Path, basePath+"/submit"):
		s.handleSubmit(w, r)
	case r.Method == http.MethodPost && constantEqual(r.URL.Path, basePath+"/cancel"):
		s.handleCancel(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *session) handlePage(w http.ResponseWriter, nonce string) {
	s.mu.Lock()
	st := s.state
	s.mu.Unlock()

	remDur := time.Until(s.expiresAt)
	if st != stateOpen || remDur <= 0 {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusGone)
		_ = renderClosedPage(w, nonce, s.spec.Title, st)
		return
	}
	remainingSec := max(int(math.Ceil(remDur.Seconds())), 1)
	remainingMs := max(remDur.Milliseconds(), 1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = renderFormPage(w, formPageData{
		Nonce:            nonce,
		Spec:             s.spec,
		CSRFToken:        s.csrf,
		VerificationCode: s.verifyCode,
		SubmitURL:        "/s/" + s.token + "/submit",
		CancelURL:        "/s/" + s.token + "/cancel",
		RemainingSeconds: remainingSec,
		RemainingMs:      remainingMs,
		MaxAttempts:      maxSubmitAttempts,
	})
}

func (s *session) validatePostOriginAndCSRF(w http.ResponseWriter, r *http.Request) bool {
	if !constantEqual(r.Header.Get("Origin"), s.origin) {
		writeJSONError(w, http.StatusForbidden, "origin_rejected", "跨源请求已被拒绝。")
		return false
	}
	if secFetch := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); secFetch != "" && secFetch != "same-origin" {
		writeJSONError(w, http.StatusForbidden, "fetch_site_rejected", "非同源请求已被拒绝。")
		return false
	}
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if !strings.HasPrefix(ct, "application/json") {
		writeJSONError(w, http.StatusUnsupportedMediaType, "invalid_content_type", "仅接受 application/json 请求。")
		return false
	}
	if !constantEqual(r.Header.Get("X-CSRF-Token"), s.csrf) {
		writeJSONError(w, http.StatusForbidden, "csrf_rejected", "会话校验令牌无效，请刷新或重新发起命令。")
		return false
	}
	return true
}

func (s *session) handleSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.validatePostOriginAndCSRF(w, r) {
		return
	}
	if time.Now().After(s.expiresAt) {
		s.mu.Lock()
		if s.state == stateOpen {
			s.state = stateFailed
		}
		s.mu.Unlock()
		writeJSONError(w, http.StatusGone, "session_expired", "本次安全录入会话已过期，请回到终端重新发起。")
		return
	}

	s.mu.Lock()
	switch s.state {
	case stateOpen:
		s.state = stateSubmitting
		s.attempts++
	case stateSubmitting:
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "submit_in_progress", "正在提交中，请勿重复点击。")
		return
	default:
		s.mu.Unlock()
		writeJSONError(w, http.StatusGone, "session_closed", "该一次性安全会话已结束。")
		return
	}
	attempts := s.attempts
	s.mu.Unlock()

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSubmitBodyBytes))
	if err != nil {
		s.failOrReopen(w, attempts, fmt.Errorf("请求体超出安全大小上限或读取失败"), true)
		return
	}
	defer zeroBytes(raw)

	var payload struct {
		Values map[string]string `json:"values"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		s.failOrReopen(w, attempts, fmt.Errorf("提交数据格式无效"), true)
		return
	}

	values, err := s.validateSubmittedValues(payload.Values)
	if err != nil {
		s.failOrReopen(w, attempts, err, true)
		return
	}

	if onSubmitBeforeGuardTestHook != nil {
		onSubmitBeforeGuardTestHook()
	}

	s.mu.Lock()
	if s.runCtx.Err() != nil || s.state != stateSubmitting {
		if s.state == stateSubmitting {
			s.state = stateFailed
		}
		s.mu.Unlock()
		clearStringMap(values)
		writeJSONError(w, http.StatusGone, "session_expired", "本次安全录入会话已超时或被中断，未向服务端发送凭据。")
		return
	}
	s.submitStarted = true
	s.mu.Unlock()

	submitCtx, submitCancel := context.WithTimeout(r.Context(), submitHandlerTimeout)
	defer submitCancel()

	res, err := s.onSubmit(submitCtx, values)
	clearStringMap(values)
	if err != nil {
		var valErr *ValidationError
		if errors.As(err, &valErr) {
			s.failOrReopen(w, attempts, valErr, true)
			return
		}
		s.mu.Lock()
		s.state = stateFailed
		s.mu.Unlock()
		if isAmbiguousSubmitError(err) {
			outErr := err
			if !errors.Is(outErr, ErrSubmitOutcomeUnknown) {
				outErr = fmt.Errorf("%w: %w", ErrSubmitOutcomeUnknown, err)
			}
			writeJSONError(w, http.StatusGatewayTimeout, "submit_outcome_unknown", "提交过程中连接中断或超时，远端是否已写入未知，请返回终端核对当前状态。")
			s.finish(outcome{err: outErr})
			return
		}
		if s.runCtx.Err() != nil {
			writeJSONError(w, http.StatusGone, "session_closed", "会话已超时或被中断，请返回终端核对最终状态。")
		} else {
			writeJSONError(w, http.StatusBadRequest, "submit_failed", "远端提交失败，请返回终端查看脱敏错误信息。")
		}
		s.finish(outcome{err: err})
		return
	}

	s.mu.Lock()
	s.state = stateDone
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":     true,
		"result": res,
	})
	s.finish(outcome{result: res})
}

func (s *session) failOrReopen(w http.ResponseWriter, attempts int, err error, retryable bool) {
	s.mu.Lock()
	if s.runCtx.Err() != nil {
		s.state = stateFailed
		s.mu.Unlock()
		writeJSONError(w, http.StatusGone, "session_expired", "本次安全录入会话已超时或被中断，未向服务端写入凭据。")
		s.finish(outcome{err: err})
		return
	}
	if !retryable || attempts >= maxSubmitAttempts {
		s.state = stateFailed
		s.mu.Unlock()
		writeJSONError(w, http.StatusGone, "max_attempts_exceeded", "超过最大重试次数，会话已关闭。请回到终端重新发起。")
		s.finish(outcome{err: err})
		return
	}
	if s.state == stateSubmitting {
		s.state = stateOpen
		s.submitStarted = false
	}
	s.mu.Unlock()
	writeJSONError(w, http.StatusUnprocessableEntity, "validation_error", err.Error())
}

func (s *session) handleCancel(w http.ResponseWriter, r *http.Request) {
	if !s.validatePostOriginAndCSRF(w, r) {
		return
	}
	s.mu.Lock()
	if s.state != stateOpen {
		st := s.state
		s.mu.Unlock()
		if st == stateSubmitting {
			writeJSONError(w, http.StatusConflict, "submit_in_progress", "正在提交中，无法取消。")
			return
		}
		writeJSONError(w, http.StatusGone, "session_closed", "会话已结束。")
		return
	}
	s.state = stateCancelled
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "cancelled": true})
	s.finish(outcome{err: ErrCancelled})
}

func (s *session) validateSubmittedValues(raw map[string]string) (map[string]string, error) {
	allowed := make(map[string]FieldSpec, len(s.spec.Fields))
	for _, f := range s.spec.Fields {
		allowed[f.Name] = f
	}
	for k := range raw {
		if _, ok := allowed[k]; !ok {
			return nil, fmt.Errorf("包含未声明的字段")
		}
	}
	out := make(map[string]string, len(s.spec.Fields))
	filled := 0
	for _, f := range s.spec.Fields {
		val := raw[f.Name]
		if !utf8.ValidString(val) || strings.ContainsRune(val, 0) {
			return nil, fmt.Errorf("字段「%s」包含无效字符或空字节", f.Label)
		}
		if f.Required && val == "" {
			return nil, fmt.Errorf("请填写「%s」", f.Label)
		}
		if f.MaxBytes > 0 && len(val) > f.MaxBytes {
			return nil, fmt.Errorf("字段「%s」超过最大 %d 字节限制", f.Label, f.MaxBytes)
		}
		if f.MaxRunes > 0 && utf8.RuneCountInString(val) > f.MaxRunes {
			return nil, fmt.Errorf("字段「%s」超过最大 %d 字符限制", f.Label, f.MaxRunes)
		}
		if val != "" {
			filled++
			out[f.Name] = val
		}
	}
	if s.spec.RequireAny && filled == 0 {
		return nil, fmt.Errorf("请至少填写一个需要更新的凭据字段")
	}
	return out, nil
}

func writeSecurityHeaders(w http.ResponseWriter, nonce string) {
	h := w.Header()
	h.Set("Content-Security-Policy", fmt.Sprintf(
		"default-src 'none'; style-src 'nonce-%s'; script-src 'nonce-%s'; connect-src 'self'; img-src 'none'; form-action 'none'; frame-ancestors 'none'; base-uri 'none'",
		nonce, nonce,
	))
	h.Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	h.Set("Pragma", "no-cache")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":      false,
		"code":    code,
		"message": message,
	})
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func constantEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// randomVerifyCode 生成 6 位人类易读核对码（剔除 0/O/1/I/L），格式如 K7P-4M9。
func randomVerifyCode() (string, error) {
	const alphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	chars := make([]byte, 7)
	for i := range 3 {
		chars[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	chars[3] = '-'
	for i := range 3 {
		chars[4+i] = alphabet[int(buf[3+i])%len(alphabet)]
	}
	return string(chars), nil
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func clearStringMap(m map[string]string) {
	for k := range m {
		delete(m, k)
	}
}
