// Agent 控制面共用请求、结构化错误和本次响应的能力回显。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	agentCapabilitiesHeader = "X-Make-Agent-Capabilities"
	PluginPackageV1         = "plugin-package-v1"
	responseLimit           = 16 << 20
)

func readResponse(body io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(body, responseLimit+1))
	if len(raw) > responseLimit {
		return nil, fmt.Errorf("response exceeds %d bytes", responseLimit)
	}
	return raw, err
}

type AgentError struct {
	HTTPStatus int    `json:"httpStatus"`
	Code       int    `json:"code"`
	Message    string `json:"msg"`
	Data       struct {
		Reason          string `json:"reason,omitempty"`
		CurrentRevision string `json:"currentRevision,omitempty"`
		RequestID       string `json:"requestId,omitempty"`
		Details         any    `json:"details,omitempty"`
	} `json:"data"`
	parsedEnvelope bool
}

// IsNotFound 仅在响应为合法业务错误信封（code == 404 且含 not_found reason）时成立；
// 网关/代理原始 HTML 404、空对象或缺少 reason 的残缺响应不会误判为业务资源不存在。
func (e *AgentError) IsNotFound() bool {
	if !e.parsedEnvelope || e.Code != 404 || strings.TrimSpace(e.Data.Reason) == "" {
		return false
	}
	if e.HTTPStatus != 404 && e.HTTPStatus != 200 {
		return false
	}
	return strings.EqualFold(e.Data.Reason, "not_found")
}

func (e *AgentError) Unwrap() error {
	if isAmbiguousGatewayCode(e.HTTPStatus) || isAmbiguousGatewayCode(e.Code) {
		return nil
	}
	switch {
	case e.Code == 401 || e.Code == authFailedCode || e.HTTPStatus == 401:
		return ErrAuthFailed
	case e.IsNotFound():
		return ErrNotFound
	}
	return nil
}

// DefiniteSubmitOutcome 标记结构化业务错误或明确 4xx 拒绝（排除网关 502/504），确保安全输入层不会因错误文案子串误判为结果未知。
func (e *AgentError) DefiniteSubmitOutcome() bool {
	if e == nil {
		return false
	}
	if isAmbiguousGatewayCode(e.HTTPStatus) || isAmbiguousGatewayCode(e.Code) {
		return false
	}
	return e.parsedEnvelope || (e.HTTPStatus >= 400 && e.HTTPStatus < 500)
}

func (e *AgentError) Error() string {
	prefix := "Agent API 错误"
	if cause := e.Unwrap(); cause != nil {
		prefix = cause.Error()
	}
	msg := fmt.Sprintf("%s [HTTP %d, code %d]: %s", prefix, e.HTTPStatus, e.Code, e.Message)
	if e.Data.Reason != "" {
		msg += " (" + e.Data.Reason + ")"
	}
	if e.Data.CurrentRevision != "" {
		msg += " currentRevision=" + e.Data.CurrentRevision
	}
	if e.Data.RequestID != "" {
		msg += " requestId=" + e.Data.RequestID
	}
	return msg
}

// Match credential values, not field names mentioned in validation messages.
// Mask PEM blocks first, including a truncated block at the end of a response.
var privateKeyMessage = regexp.MustCompile(`(?is)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)

var unsafeMessage = regexp.MustCompile(
	`(?i)\bbearer\s+[^\s,;]+` +
		`|\bcookie\s*:\s*[^\r\n]+` +
		`|["']?\b(?:password|(?:client[_-]?)?secret|(?:access[_-]?|refresh[_-]?)?token|api[_-]?key|authorization|cookie|archiveBase64)["']?\s*[:=]\s*` +
		`(?:"(?:\\.|[^"\\])*(?:"|$)|'(?:\\.|[^'\\])*(?:'|$)|(?:bearer|basic)\s+\S+|[^\s,;]+)` +
		`|\beyJ[\w-]+\.[\w-]+\.[\w-]+` +
		`|[a-z0-9+/]{96,}={0,2}`)

func safeDetail(v any, clean func(string) string) any {
	switch x := v.(type) {
	case []any:
		out := []any{}
		for _, item := range x {
			if filtered := safeDetail(item, clean); filtered != nil {
				out = append(out, filtered)
			}
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for _, key := range []string{"code", "field", "path", "reason", "limit", "max", "min", "expectedVersion", "currentVersion", "pluginKey", "bindingId", "currentRevision", "requestId", "expectedConfigVersionId", "expectedImpactDigest"} {
			switch value := x[key].(type) {
			case string:
				out[key] = clean(value)
			case float64, bool:
				out[key] = value
			}
		}
		return out
	}
	return nil
}

func sanitizeServerMessage(value string, headers [][2]string) string {
	value = privateKeyMessage.ReplaceAllString(value, "[REDACTED]")
	value = unsafeMessage.ReplaceAllString(value, "[REDACTED]")
	for _, header := range headers {
		if !debugCredentialHeader(header[0]) {
			continue
		}
		secret := strings.TrimPrefix(header[1], "Bearer ")
		if secret != "" {
			value = strings.ReplaceAll(value, secret, "[REDACTED]")
		}
	}
	return value
}

func checkAgentResponse(status int, raw []byte, headers [][2]string) error {
	var head struct {
		Code *int    `json:"code"`
		Msg  *string `json:"msg"`
	}
	headErr := json.Unmarshal(raw, &head)
	if (headErr != nil || head.Code == nil) && status < 400 {
		if headErr != nil {
			return &AmbiguousResponseError{HTTPStatus: status, Err: fmt.Errorf("无效的 Agent 响应: %w", headErr)}
		}
		return &AmbiguousResponseError{HTTPStatus: status, Err: fmt.Errorf("无效的 Agent 响应: 缺少 code")}
	}
	if status == 200 && head.Code != nil && *head.Code == 200 {
		return nil
	}
	clean := func(value string) string {
		return sanitizeServerMessage(value, headers)
	}
	if parsed, ok := parseStrictErrorEnvelope(raw); ok {
		parsed.HTTPStatus = status
		parsed.Message = clean(parsed.Message)
		parsed.Data.Reason = clean(parsed.Data.Reason)
		parsed.Data.RequestID = clean(parsed.Data.RequestID)
		parsed.Data.CurrentRevision = clean(parsed.Data.CurrentRevision)
		parsed.Data.Details = safeDetail(parsed.Data.Details, clean)
		if isAmbiguousGatewayCode(status) || isAmbiguousGatewayCode(parsed.Code) {
			return &AmbiguousResponseError{HTTPStatus: status, Err: &parsed}
		}
		return &parsed
	}
	var e AgentError
	_ = json.Unmarshal(raw, &e)
	if head.Code != nil {
		e.Code = *head.Code
	}
	e.HTTPStatus = status
	e.parsedEnvelope = false
	e.Message = clean(e.Message)
	e.Data.Reason = clean(e.Data.Reason)
	e.Data.RequestID = clean(e.Data.RequestID)
	e.Data.CurrentRevision = clean(e.Data.CurrentRevision)
	e.Data.Details = safeDetail(e.Data.Details, clean)
	if isAmbiguousGatewayCode(status) || isAmbiguousGatewayCode(e.Code) {
		return &AmbiguousResponseError{HTTPStatus: status, Err: &e}
	}
	return &e
}

const (
	maxErrorReasonChars        = 128
	maxErrorRequestIDChars     = 128
	maxErrorRevisionChars      = 256
	maxErrorDetailsBytes       = 65536
	maxErrorDetailsDepth       = 16
	maxErrorDetailsNodes       = 8192
	maxErrorDetailsProperties  = 128
	maxErrorDetailsArrayItems  = 256
	maxErrorDetailsStringChars = 32768
	maxErrorDetailsKeyChars    = 128
)

// parseStrictErrorEnvelope 严格对齐公开 OpenAPI Error Schema（root: code[400..599]/msg[0..4096]/data；
// data: reason[1..128] + 可选 requestId[1..128]、currentRevision(不透明 ASCII 令牌或 0..9007199254740991 整数)、
// 非 null 对象 details），拒绝重复键、大小写冲突键、未知字段与错误类型的可选字段，
// 避免异常 404 信封被误判为可进入创建的业务 not_found。
func parseStrictErrorEnvelope(raw []byte) (AgentError, bool) {
	var e AgentError
	rootFields, err := decodeStrictJSONObject(raw, []string{"code", "msg", "data"}, nil)
	if err != nil {
		return e, false
	}
	code, err := decodeExactInt64(rootFields["code"])
	if err != nil || code < 400 || code > 599 {
		return e, false
	}
	msg, err := decodeExactString(rootFields["msg"])
	if err != nil || utf8.RuneCountInString(msg) > maxEnvelopeMsgChars {
		return e, false
	}
	dataFields, err := decodeStrictJSONObject(rootFields["data"], []string{"reason"}, []string{"requestId", "currentRevision", "details"})
	if err != nil {
		return e, false
	}
	reason, err := decodeExactString(dataFields["reason"])
	if err != nil || strings.TrimSpace(reason) == "" || utf8.RuneCountInString(reason) > maxErrorReasonChars {
		return e, false
	}
	e.Code = int(code)
	e.Message = msg
	e.Data.Reason = reason
	if reqRaw, present := dataFields["requestId"]; present {
		reqID, err := decodeExactString(reqRaw)
		if err != nil {
			return AgentError{}, false
		}
		if n := utf8.RuneCountInString(reqID); n < 1 || n > maxErrorRequestIDChars {
			return AgentError{}, false
		}
		e.Data.RequestID = reqID
	}
	if revRaw, present := dataFields["currentRevision"]; present {
		rev, ok := decodeStrictCurrentRevision(revRaw)
		if !ok {
			return AgentError{}, false
		}
		e.Data.CurrentRevision = rev
	}
	if detRaw, present := dataFields["details"]; present {
		details, ok := decodeStrictErrorDetails(detRaw)
		if !ok {
			return AgentError{}, false
		}
		e.Data.Details = details
	}
	e.parsedEnvelope = true
	return e, true
}

func decodeStrictCurrentRevision(raw json.RawMessage) (string, bool) {
	if s, err := decodeExactString(raw); err == nil {
		if len(s) < 1 || len(s) > maxErrorRevisionChars {
			return "", false
		}
		for i := 0; i < len(s); i++ {
			if s[i] < '!' || s[i] > '~' {
				return "", false
			}
		}
		return s, true
	}
	if n, err := decodeExactInt64(raw); err == nil {
		if n < 0 || n > maxSafeJSONInt {
			return "", false
		}
		return strconv.FormatInt(n, 10), true
	}
	return "", false
}

type detailsBudget struct {
	nodes int
}

func (b *detailsBudget) takeNode() bool {
	b.nodes++
	return b.nodes <= maxErrorDetailsNodes
}

// decodeStrictErrorDetails 按 OpenAPI Error.data.details 的全部 x-make-json-limits 约束递归解析非 null JSON 对象：
// 拒绝非法 UTF-8、重复对象键，并在每一层强制 maxBytes/maxDepth/maxNodes/maxPropertiesPerObject/maxArrayItems/maxStringCharacters/maxKeyCharacters。
func decodeStrictErrorDetails(raw json.RawMessage) (map[string]any, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || len(trimmed) > maxErrorDetailsBytes || trimmed[0] != '{' || !utf8.Valid(trimmed) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, false
	}
	var budget detailsBudget
	m, ok := parseStrictDetailsObject(dec, 1, &budget)
	if !ok {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return m, true
}

func parseStrictDetailsObject(dec *json.Decoder, depth int, budget *detailsBudget) (map[string]any, bool) {
	if depth > maxErrorDetailsDepth || !budget.takeNode() {
		return nil, false
	}
	out := make(map[string]any)
	for dec.More() {
		if len(out) >= maxErrorDetailsProperties {
			return nil, false
		}
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := keyTok.(string)
		if !ok || utf8.RuneCountInString(key) > maxErrorDetailsKeyChars {
			return nil, false
		}
		if _, dup := out[key]; dup {
			return nil, false
		}
		val, ok := parseStrictDetailsValue(dec, depth+1, budget)
		if !ok {
			return nil, false
		}
		out[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return nil, false
	}
	return out, true
}

func parseStrictDetailsArray(dec *json.Decoder, depth int, budget *detailsBudget) ([]any, bool) {
	if depth > maxErrorDetailsDepth || !budget.takeNode() {
		return nil, false
	}
	out := make([]any, 0)
	for dec.More() {
		if len(out) >= maxErrorDetailsArrayItems {
			return nil, false
		}
		item, ok := parseStrictDetailsValue(dec, depth+1, budget)
		if !ok {
			return nil, false
		}
		out = append(out, item)
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if d, ok := endTok.(json.Delim); !ok || d != ']' {
		return nil, false
	}
	return out, true
}

func parseStrictDetailsValue(dec *json.Decoder, depth int, budget *detailsBudget) (any, bool) {
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			return parseStrictDetailsObject(dec, depth, budget)
		case '[':
			return parseStrictDetailsArray(dec, depth, budget)
		default:
			return nil, false
		}
	case string:
		if !budget.takeNode() || utf8.RuneCountInString(v) > maxErrorDetailsStringChars {
			return nil, false
		}
		return v, true
	case float64, bool, nil:
		if !budget.takeNode() {
			return nil, false
		}
		return v, true
	default:
		return nil, false
	}
}

// Capabilities is tied to a single response, never a client's previous request.
type Capabilities struct{ accepted []string }

func (c *Capabilities) setCapabilities(values []string) { c.accepted = values }
func (c Capabilities) Accepts(name string) bool {
	for _, v := range c.accepted {
		for _, part := range strings.Split(v, ",") {
			if strings.TrimSpace(part) == name {
				return true
			}
		}
	}
	return false
}

type agentEnvelope[T any] struct {
	Capabilities
	Data       T `json:"data"`
	Pagination struct {
		Total int `json:"total"`
	} `json:"pagination"`
}

func agentCall[T any](c *Client, app, path, verb string, body any) (*T, error) {
	return agentCallContext[T](context.Background(), c, app, path, verb, body)
}

func agentCallContext[T any](ctx context.Context, c *Client, app, path, verb string, body any) (*T, error) {
	var r agentEnvelope[*T]
	if err := c.ForApp(app).requestContext(ctx, "POST", "MakeService."+verb, "/agent/v1/"+path, body, &r); err != nil {
		return nil, fmt.Errorf("Agent 响应: %w", err)
	}
	if r.Data == nil {
		return nil, &AmbiguousResponseError{HTTPStatus: http.StatusOK, Err: fmt.Errorf("Agent 响应缺少 key 或 data")}
	}
	if ack, ok := any(r.Data).(interface{ setCapabilities([]string) }); ok {
		ack.setCapabilities(r.accepted)
	}
	return r.Data, nil
}
