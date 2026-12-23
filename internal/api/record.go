/**
 * [INPUT]: 依赖 bytes、encoding/json、errors、fmt、net/http、strings、internal/trace、Client.do / Client.post、writeStatusErr
 * [OUTPUT]: 对外提供记录读写、批量创建回执与结果待确认错误、列表及聚合查询
 * [POS]: 已知 appKey 时通过 ForApp 副本携带 X-Make-App-Key；internal/api 的 Data Service 层，封装 Record CRUD 与聚合统计（/data/v1/aggregate，声明式 GROUP BY），与 client.go 的 Meta Service 层平级；ListRecords / AggregateRecords 共用 listPage 按业务码解码分页行或错误详情
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/qfeius/makecli/internal/trace"
)

// ---------------------------------- 数据类型 ----------------------------------

// ErrBulkCreateOutcomeUnknown 表示无法从本次调用确认哪些记录已提交。
var ErrBulkCreateOutcomeUnknown = errors.New("批量创建结果待确认")

// BulkCreateRecordsResult 包含已完成批次的统计和逐条回执。
type BulkCreateRecordsResult struct {
	Total        int
	SuccessCount int
	FailedCount  int
	Items        []BulkCreateRecordItem
}

// BulkCreateRecordItem 用从零开始的索引对应请求中的记录。
type BulkCreateRecordItem struct {
	Index    int
	Code     int
	RecordID string
	Message  string
}

// DeleteRecordResult 描述批量删除中单条记录的处理结果
type DeleteRecordResult struct {
	RecordID string `json:"recordID"`
	Code     int    `json:"code"`
	Message  string `json:"msg"`
}

// SortField 描述排序键与方向：Record 列表以 FieldKey 引用字段，聚合查询还可以 Alias 引用 group / aggregates 声明的别名。
// 两个引用键互斥且由服务端裁决，CLI 只透传
type SortField struct {
	FieldKey string `json:"fieldKey,omitempty"`
	Alias    string `json:"alias,omitempty"`
	Order    string `json:"order"` // "asc" | "desc"
}

// ListRecordOpts 封装 ListRecords 的可选参数
// Filter 为可选的 CEL 表达式文本（原样透传，由服务端校验），空串时不发送
type ListRecordOpts struct {
	Fields []string
	Sort   []SortField
	Filter string
	Page   int
	Size   int
}

// GroupField 是聚合查询的分组维度。FieldKey 引用 Schema 中可读的业务字段。
// 直接分组使用 capabilities.aggregable=true，Lookup 按关联 ID 分组。
// DateTime 保持 aggregable=false，分桶时须在同一 GroupField 传 Granularity。Date 可以省略 Granularity。
// 粒度由 Data API 校验。Alias 缺省时输出列名为 FieldKey。
type GroupField struct {
	FieldKey    string `json:"fieldKey"`
	Granularity string `json:"granularity,omitempty"`
	Alias       string `json:"alias,omitempty"`
}

// AggregateField 是聚合查询的指标（aggregates 元素）：count 不带 FieldKey；Alias 是该指标在响应、aggregateFilter 与 sort 中的引用名
type AggregateField struct {
	FieldKey  string `json:"fieldKey,omitempty"`
	Aggregate string `json:"aggregate"`
	Alias     string `json:"alias"`
}

// AggregateOpts 封装 AggregateRecords 的参数
// Filter（聚合前，WHERE）与 AggregateFilter（聚合后，HAVING）均为 CEL 文本，空串时不发送；Group 为空即单行全局聚合
type AggregateOpts struct {
	Group           []GroupField
	Aggregates      []AggregateField
	Filter          string
	AggregateFilter string
	Sort            []SortField
	Page            int
	Size            int
}

// ---------------------------------- Record 操作 ----------------------------------

// BulkCreateRecords 同步提交一批记录，并检查回执是否与输入相符。
func (c *Client) BulkCreateRecords(appKey, entityKey string, records []json.RawMessage) (BulkCreateRecordsResult, error) {
	scoped, transport := c.bulkCreateClient(appKey)
	request := map[string]any{"appKey": appKey, "entityKey": entityKey, "data": records}
	const target = "MakeService.BulkCreateResource"
	const path = "/data/v1/record"
	if c.debug != nil {
		_, _ = fmt.Fprintf(c.debug.w, "\n→ POST %s  %s  records=%d traceId=%s\n", path, target, len(records), trace.TraceID())
	}
	var response bulkCreateResponse
	err := scoped.do(target, path, request, &response)
	if c.debug != nil {
		_, _ = fmt.Fprintf(c.debug.w, "← %d %s  code=%d\n", transport.status, http.StatusText(transport.status), response.Code)
	}
	return response.batch(transport.status, len(records), err)
}

type bulkCreateResponse struct {
	Code    int             `json:"code"`
	Message string          `json:"msg"`
	Data    json.RawMessage `json:"data"`
}

func (response bulkCreateResponse) batch(status, requested int, requestErr error) (BulkCreateRecordsResult, error) {
	// 发包前明确失败（如本地 JWT 过期）从未向服务端发送任何记录，绝不误判为结果未知。
	var preSend *PreSendError
	if errors.As(requestErr, &preSend) {
		return BulkCreateRecordsResult{}, requestErr
	}
	if requestErr != nil && !errors.Is(requestErr, ErrAuthFailed) {
		return BulkCreateRecordsResult{}, fmt.Errorf("%w: %w", ErrBulkCreateOutcomeUnknown, requestErr)
	}
	if response.allowsReceipt(status) {
		if requestErr != nil {
			return BulkCreateRecordsResult{}, requestErr
		}
		if response.Code == http.StatusOK && status < http.StatusBadRequest {
			return decodeBulkCreateRecords(response.Data, requested)
		}
		if response.Code >= http.StatusBadRequest {
			return BulkCreateRecordsResult{}, writeStatusErr(response.Code, response.Message, response.Data)
		}
	}
	return BulkCreateRecordsResult{}, fmt.Errorf("%w: HTTP %d, 业务码 %d", ErrBulkCreateOutcomeUnknown, status, response.Code)
}

func (response bulkCreateResponse) allowsReceipt(status int) bool {
	if status == http.StatusRequestTimeout || response.Code == http.StatusRequestTimeout {
		return false
	}
	const statusClassSize = 100
	const successClass = http.StatusOK / statusClassSize
	const clientErrorClass = http.StatusBadRequest / statusClassSize
	const serverErrorClass = http.StatusInternalServerError / statusClassSize
	switch status / statusClassSize {
	case successClass, clientErrorClass:
		// Make 的明确拒绝可以使用自定义业务码。5xx 的提交结果待确认。
		return response.Code/statusClassSize != serverErrorClass
	default:
		return false
	}
}

type bulkCreateItemPayload struct {
	Index    *int   `json:"index"`
	Code     int    `json:"code"`
	RecordID string `json:"recordID"`
	Message  string `json:"msg"`
}

func decodeBulkCreateRecords(raw json.RawMessage, requested int) (BulkCreateRecordsResult, error) {
	var response struct {
		Total        int                     `json:"total"`
		SuccessCount *int                    `json:"successCount"`
		FailedCount  *int                    `json:"failedCount"`
		Items        []bulkCreateItemPayload `json:"items"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return BulkCreateRecordsResult{}, fmt.Errorf("%w: 解析批量回执: %w", ErrBulkCreateOutcomeUnknown, err)
	}
	if response.Total != requested || len(response.Items) != requested || response.SuccessCount == nil || response.FailedCount == nil {
		return BulkCreateRecordsResult{}, fmt.Errorf("%w: 批量回执条数或统计缺失", ErrBulkCreateOutcomeUnknown)
	}
	items, succeeded, err := decodeBulkCreateItems(response.Items)
	if err != nil {
		return BulkCreateRecordsResult{}, err
	}
	failed := requested - succeeded
	if *response.SuccessCount != succeeded || *response.FailedCount != failed {
		return BulkCreateRecordsResult{}, fmt.Errorf("%w: 批量回执计数与逐条结果不一致", ErrBulkCreateOutcomeUnknown)
	}
	return BulkCreateRecordsResult{Total: requested, SuccessCount: succeeded, FailedCount: failed, Items: items}, nil
}

func decodeBulkCreateItems(payload []bulkCreateItemPayload) ([]BulkCreateRecordItem, int, error) {
	items := make([]BulkCreateRecordItem, len(payload))
	succeeded := 0
	for position, item := range payload {
		if item.Index == nil || *item.Index != position || item.Code <= 0 {
			return nil, 0, fmt.Errorf("%w: 第 %d 条回执的索引或业务码无效", ErrBulkCreateOutcomeUnknown, position+1)
		}
		if item.Code == http.StatusOK && strings.TrimSpace(item.RecordID) == "" {
			return nil, 0, fmt.Errorf("%w: 第 %d 条回执缺少记录 ID", ErrBulkCreateOutcomeUnknown, position+1)
		}
		if item.Code == http.StatusOK {
			succeeded++
		}
		items[position] = BulkCreateRecordItem{Index: position, Code: item.Code, RecordID: item.RecordID, Message: item.Message}
	}
	return items, succeeded, nil
}

// bulkCreateTransport 观察本次 HTTP 状态，避免把网关错误误报为已完成批次。
type bulkCreateTransport struct {
	http.RoundTripper
	status int
}

func (transport *bulkCreateTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.RoundTripper.RoundTrip(request)
	if response != nil {
		transport.status = response.StatusCode
	}
	return response, err
}

func (c *Client) bulkCreateClient(appKey string) (*Client, *bulkCreateTransport) {
	scoped := c.ForApp(appKey)
	httpClient := *scoped.httpClient
	activeTransport := httpClient.Transport
	if activeTransport == nil {
		activeTransport = http.DefaultTransport
	}
	transport := &bulkCreateTransport{RoundTripper: activeTransport}
	httpClient.Transport = transport
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	scoped.httpClient = &httpClient
	scoped.debug = nil
	return scoped, transport
}

// CreateRecord 调用 MakeService.CreateResource 创建一条记录
// 返回新创建记录的 recordID
func (c *Client) CreateRecord(appKey, entityKey string, data map[string]any) (string, error) {
	c = c.ForApp(appKey)
	reqBody := map[string]any{
		"appKey":    appKey,
		"entityKey": entityKey,
		"data":      data,
	}
	var result struct {
		Code    int             `json:"code"`
		Message string          `json:"msg"`
		Data    json.RawMessage `json:"data"` // 成败两种形态，判完 code 再按需解析
	}
	if err := c.do("MakeService.CreateResource", "/data/v1/record", reqBody, &result); err != nil {
		return "", err
	}
	if result.Code != 200 {
		return "", writeStatusErr(result.Code, result.Message, result.Data)
	}
	var created struct {
		RecordID string `json:"recordID"`
	}
	if err := json.Unmarshal(result.Data, &created); err != nil {
		return "", fmt.Errorf("无效的响应格式: %w", err)
	}
	return created.RecordID, nil
}

// GetRecord 调用 MakeService.GetResource 获取单条记录
// 返回记录的动态字段 map，其中 JSON 数字保留为 json.Number。
func (c *Client) GetRecord(appKey, entityKey, recordID string) (map[string]any, error) {
	c = c.ForApp(appKey)
	reqBody := map[string]any{
		"appKey":    appKey,
		"entityKey": entityKey,
		"recordID":  recordID,
	}
	var result struct {
		Code    int             `json:"code"`
		Message string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
	}
	if err := c.do("MakeService.GetResource", "/data/v1/record", reqBody, &result); err != nil {
		return nil, err
	}
	if result.Code != 200 {
		return nil, fmt.Errorf("API 错误 [%d]: %s", result.Code, result.Message)
	}
	if len(result.Data) == 0 {
		return nil, nil
	}
	var data map[string]any
	decoder := json.NewDecoder(bytes.NewReader(result.Data))
	decoder.UseNumber()
	if err := decoder.Decode(&data); err != nil {
		return nil, fmt.Errorf("无效的响应格式: %w", err)
	}
	return data, nil
}

// UpdateRecord 调用 MakeService.UpdateResource 更新单条记录
func (c *Client) UpdateRecord(appKey, entityKey, recordID string, data map[string]any) error {
	c = c.ForApp(appKey)
	body := map[string]any{
		"appKey":    appKey,
		"entityKey": entityKey,
		"recordID":  recordID,
		"data":      data,
	}
	return c.post("MakeService.UpdateResource", "/data/v1/record", body)
}

// UpdateRecordsBatch 调用 MakeService.UpdateResource 批量更新多条记录
//
// 路由设计：CLI 的 `record update` 命令根据 recordID 数量透明路由——
// 单条走 UpdateRecord（/data/v1/record），多条走本方法（/data/v1/field）。
// 用户无需感知两个不同的 API 端点。
// data 的 key 应该是 fieldKey（英文标识符）。
func (c *Client) UpdateRecordsBatch(appKey, entityKey string, recordIDs []string, data map[string]any) error {
	c = c.ForApp(appKey)
	body := map[string]any{
		"appKey":       appKey,
		"entityKey":    entityKey,
		"recordIDList": recordIDs,
		"data":         data,
	}
	return c.post("MakeService.UpdateResource", "/data/v1/field", body)
}

// DeleteRecords 调用 MakeService.DeleteResource 批量删除记录
// 返回每条记录的删除结果
func (c *Client) DeleteRecords(appKey, entityKey string, recordIDs []string) ([]DeleteRecordResult, error) {
	c = c.ForApp(appKey)
	reqBody := map[string]any{
		"appKey":       appKey,
		"entityKey":    entityKey,
		"recordIDList": recordIDs,
	}
	var result struct {
		Code    int                  `json:"code"`
		Message string               `json:"msg"`
		Data    []DeleteRecordResult `json:"data"`
	}
	if err := c.do("MakeService.DeleteResource", "/data/v1/record", reqBody, &result); err != nil {
		return nil, err
	}
	if result.Code != 200 {
		return nil, fmt.Errorf("API 错误 [%d]: %s", result.Code, result.Message)
	}
	return result.Data, nil
}

// ListRecords 调用 MakeService.ListResources 分页查询记录列表
// 返回记录列表和服务端 total 数量
// fields/sort 字段名使用 fieldKey（英文标识符）
func (c *Client) ListRecords(appKey, entityKey string, opts ListRecordOpts) ([]map[string]any, int, error) {
	c = c.ForApp(appKey)
	reqBody := map[string]any{
		"appKey":     appKey,
		"entityKey":  entityKey,
		"pagination": map[string]any{"page": opts.Page, "size": opts.Size},
	}
	if len(opts.Fields) > 0 {
		reqBody["fields"] = opts.Fields
	}
	if len(opts.Sort) > 0 {
		reqBody["sort"] = opts.Sort
	}
	if opts.Filter != "" {
		reqBody["filter"] = expression(opts.Filter)
	}
	return c.listPage("/data/v1/record", reqBody)
}

// AggregateRecords 调用 MakeService.ListResources 对单个 Entity 做服务端聚合统计（POST /data/v1/aggregate）
// 返回分组行列表（维度列为 {value,label}，指标列为裸数值）和分组总行数
func (c *Client) AggregateRecords(appKey, entityKey string, opts AggregateOpts) ([]map[string]any, int, error) {
	c = c.ForApp(appKey)
	reqBody := map[string]any{
		"appKey":     appKey,
		"entityKey":  entityKey,
		"aggregates": opts.Aggregates,
		"pagination": map[string]any{"page": opts.Page, "size": opts.Size},
	}
	if len(opts.Group) > 0 {
		reqBody["group"] = opts.Group
	}
	if len(opts.Sort) > 0 {
		reqBody["sort"] = opts.Sort
	}
	if opts.Filter != "" {
		reqBody["filter"] = expression(opts.Filter)
	}
	if opts.AggregateFilter != "" {
		reqBody["aggregateFilter"] = expression(opts.AggregateFilter)
	}
	return c.listPage("/data/v1/aggregate", reqBody)
}

// expression 把 CEL 文本包成服务端的 Expression 对象（原样透传，合法性由服务端裁决）
func expression(cel string) map[string]any {
	return map[string]any{"expression": cel}
}

// listPage 发送 MakeService.ListResources 请求并解码分页响应，返回行列表与服务端 total
func (c *Client) listPage(path string, reqBody map[string]any) ([]map[string]any, int, error) {
	var result struct {
		Code       int             `json:"code"`
		Message    string          `json:"msg"`
		Data       json.RawMessage `json:"data"`
		Pagination struct {
			Total int `json:"total"`
		} `json:"pagination"`
	}
	if err := c.do("MakeService.ListResources", path, reqBody, &result); err != nil {
		return nil, 0, err
	}
	if result.Code != 200 {
		// 错误响应的 data 可以携带 errors 对象，成功响应的 data 才是行数组。
		var details struct {
			Errors []struct {
				Path       string `json:"path"`
				Message    string `json:"message"`
				Suggestion string `json:"suggestion"`
			} `json:"errors"`
		}
		var message strings.Builder
		_, _ = fmt.Fprintf(&message, "API 错误 [%d]: %s", result.Code, result.Message)
		if json.Unmarshal(result.Data, &details) == nil {
			for _, detail := range details.Errors {
				_, _ = fmt.Fprintf(&message, "\n  %s: %s", detail.Path, detail.Message)
				if detail.Suggestion != "" {
					_, _ = fmt.Fprintf(&message, "\n    建议：%s", detail.Suggestion)
				}
			}
		}
		return nil, 0, errors.New(message.String())
	}
	var rows []map[string]any
	if len(result.Data) > 0 {
		if err := json.Unmarshal(result.Data, &rows); err != nil {
			return nil, 0, fmt.Errorf("无效的响应格式: %w", err)
		}
	}
	return rows, result.Pagination.Total, nil
}
