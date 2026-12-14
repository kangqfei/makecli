/**
 * [INPUT]: 依赖 Meta 的 App 配对信息、Client.ForApp、requestContext 和敏感请求调试脱敏
 * [OUTPUT]: 提供事件应用环境解析、事件目录、事件组、通知与人工重试的客户端方法
 * [POS]: internal/api 的 Change 管理接口，appKey 表达实际环境中的应用归属
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

const (
	eventCatalogPath      = "/change/v1/event-catalog"
	eventSubscriptionPath = "/change/v1/subscription"
	eventNotificationPath = "/change/v1/notification"
	eventGetTarget        = "MakeService.GetResource"
	eventListTarget       = "MakeService.ListResources"
)

var errEventRedirect = errors.New("事件接口返回重定向，请检查 Make 后端地址")

// ResolveEventAppKey returns the selected environment's key for Change, which authorizes the actual App.
func (c *Client) ResolveEventAppKey(ctx context.Context, key, role string) (string, error) {
	app, err := c.eventClient().GetAppContext(ctx, key)
	if errors.Is(err, errEventRedirect) {
		return "", errEventRedirect
	}
	if err != nil {
		return "", fmt.Errorf("resolve app %q: %w", key, err)
	}
	if app.Key != key {
		return "", fmt.Errorf("unexpected App key in metadata for %q", key)
	}
	if app.Role() == RoleBeta {
		return "", fmt.Errorf("use the main App key; the beta environment is selected by default")
	}
	if role == RoleBeta {
		target, err := app.KeyForEnv(EnvBeta)
		if err != nil {
			return "", fmt.Errorf("%w; for production, specify --appRole prod", err)
		}
		return target, nil
	}
	return app.Key, nil
}

type EventCatalog struct {
	AppKey  string        `json:"appKey"`
	Objects []EventObject `json:"objects"`
}

type EventObject struct {
	Key        string   `json:"key"`
	Name       string   `json:"name"`
	EventTypes []string `json:"eventTypes"`
}

type EventSubscription struct {
	ID                 string                  `json:"subscriptionId"`
	AppKey             string                  `json:"appKey"`
	Name               string                  `json:"name"`
	Schema             string                  `json:"schema"`
	ConfigVersion      string                  `json:"configVersion"`
	Callback           EventCallback           `json:"callback"`
	Deleted            bool                    `json:"deleted"`
	CreatedAt          string                  `json:"createdAt"`
	UpdatedAt          string                  `json:"updatedAt"`
	EventSubscriptions []EventSubscriptionItem `json:"eventSubscriptions"`
	RunAs              json.RawMessage         `json:"runAs,omitempty"`
}

type EventCallback struct {
	URL                         string `json:"url"`
	VerificationTokenConfigured bool   `json:"verificationTokenConfigured"`
	EncryptionEnabled           bool   `json:"encryptionEnabled"`
	KeyID                       string `json:"keyId,omitempty"`
	SecurityVersion             string `json:"securityVersion,omitempty"`
}

type EventSubscriptionItem struct {
	ID              string                `json:"itemId,omitempty"`
	EntityKey       string                `json:"entityKey"`
	EventTypes      []string              `json:"eventTypes"`
	Fields          *[]string             `json:"fields,omitempty"`
	Removed         *bool                 `json:"removed,omitempty"`
	DeliverySummary *EventDeliverySummary `json:"deliverySummary,omitempty"`
}

type EventDeliverySummary struct {
	BlockedNotificationID *string `json:"blockedNotificationId"`
	PendingCount          int64   `json:"pendingCount"`
}

type EventNotificationFilter struct {
	SubscriptionID string   `json:"subscriptionId,omitempty"`
	EntityKey      string   `json:"entityKey,omitempty"`
	RecordID       string   `json:"recordID,omitempty"`
	NotificationID string   `json:"notificationId,omitempty"`
	EventID        string   `json:"eventId,omitempty"`
	Statuses       []string `json:"statuses,omitempty"`
	EventTimeFrom  string   `json:"eventTimeFrom,omitempty"`
	EventTimeTo    string   `json:"eventTimeTo,omitempty"`
}

type EventNotificationSummary struct {
	EventNotificationState
	SubscriptionName    string        `json:"subscriptionName"`
	SubscriptionDeleted bool          `json:"subscriptionDeleted"`
	EventID             string        `json:"eventId"`
	EventType           string        `json:"eventType"`
	AppKey              string        `json:"appKey"`
	EntityKey           string        `json:"entityKey"`
	RecordID            string        `json:"recordID"`
	Schema              string        `json:"schema"`
	ConfigVersion       string        `json:"configVersion"`
	EventTime           string        `json:"eventTime"`
	CreatedAt           string        `json:"createdAt"`
	UpdatedAt           string        `json:"updatedAt"`
	ErrorStage          string        `json:"errorStage,omitempty"`
	LastAttemptAt       string        `json:"lastAttemptAt,omitempty"`
	SuccessAt           string        `json:"successAt,omitempty"`
	LastError           *EventFailure `json:"lastError,omitempty"`
}

type EventNotification struct {
	EventNotificationSummary
	Attempts    []EventDeliveryAttempt `json:"attempts"`
	CanRetry    bool                   `json:"canRetry"`
	PayloadText *string                `json:"payloadText,omitempty"`
	PayloadHash *string                `json:"payloadHash,omitempty"`
}

type EventDeliveryAttempt struct {
	Phase                    string            `json:"phase,omitempty"`
	AttemptNo                int64             `json:"attemptNo"`
	StartedAt                string            `json:"startedAt,omitempty"`
	EndedAt                  string            `json:"endedAt,omitempty"`
	TargetURL                string            `json:"targetUrl,omitempty"`
	HTTPSent                 *bool             `json:"httpSent,omitempty"`
	HTTPStatus               *int              `json:"httpStatus,omitempty"`
	DurationMS               *int64            `json:"durationMs,omitempty"`
	ResponseHeaders          map[string]string `json:"responseHeaders,omitempty"`
	ResponseBodyPresent      *bool             `json:"responseBodyPresent,omitempty"`
	ResponsePreviewAvailable bool              `json:"responsePreviewAvailable"`
	ResponseBodyPreview      *string           `json:"responseBodyPreview,omitempty"`
	Error                    *EventFailure     `json:"error,omitempty"`
}

type EventFailure struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

type EventNotificationState struct {
	NotificationID      string `json:"notificationId"`
	SubscriptionID      string `json:"subscriptionId"`
	ItemID              string `json:"itemId"`
	Seq                 string `json:"seq"`
	Status              string `json:"status"`
	AttemptCount        int64  `json:"attemptCount"`
	AutoAttemptCount    int64  `json:"autoAttemptCount"`
	ProcessAttemptCount int64  `json:"processAttemptCount"`
	NextRetryAt         string `json:"nextRetryAt,omitempty"`
}

type EventPagination struct {
	Page  int   `json:"page"`
	Size  int   `json:"size"`
	Total int64 `json:"total"`
}

type eventPageRequest struct {
	Page int `json:"page"`
	Size int `json:"size"`
}

func (c *Client) GetEventCatalog(ctx context.Context, appKey string) (*EventCatalog, error) {
	var catalog EventCatalog
	_, err := c.requestEvent(ctx, appKey, eventGetTarget, eventCatalogPath, map[string]string{"appKey": appKey}, &catalog)
	if err != nil {
		return nil, err
	}
	if catalog.AppKey != appKey || catalog.Objects == nil {
		return nil, fmt.Errorf("无效的事件目录响应")
	}
	return &catalog, nil
}

func (c *Client) ListEventSubscriptions(ctx context.Context, appKey, name string, page, size int) ([]EventSubscription, *EventPagination, error) {
	body := struct {
		AppKey     string           `json:"appKey"`
		Name       string           `json:"name,omitempty"`
		Pagination eventPageRequest `json:"pagination"`
	}{AppKey: appKey, Name: name, Pagination: eventPageRequest{Page: page, Size: size}}
	var items []EventSubscription
	pagination, err := c.requestEvent(ctx, appKey, eventListTarget, eventSubscriptionPath, body, &items)
	return items, pagination, err
}

func (c *Client) GetEventSubscription(ctx context.Context, appKey, id string) (*EventSubscription, error) {
	body := map[string]string{"appKey": appKey, "subscriptionId": id}
	var subscription EventSubscription
	_, err := c.requestEvent(ctx, appKey, eventGetTarget, eventSubscriptionPath, body, &subscription)
	if err != nil {
		return nil, err
	}
	if subscription.AppKey != appKey || subscription.ID != id {
		return nil, fmt.Errorf("无效的事件组响应")
	}
	return &subscription, nil
}

func (c *Client) ListEventNotifications(ctx context.Context, appKey string, filter EventNotificationFilter, page, size int) ([]EventNotificationSummary, *EventPagination, error) {
	body := struct {
		AppKey string `json:"appKey"`
		EventNotificationFilter
		Pagination eventPageRequest `json:"pagination"`
	}{AppKey: appKey, EventNotificationFilter: filter, Pagination: eventPageRequest{Page: page, Size: size}}
	var items []EventNotificationSummary
	pagination, err := c.requestEvent(ctx, appKey, eventListTarget, eventNotificationPath, body, &items)
	return items, pagination, err
}

func (c *Client) GetEventNotification(ctx context.Context, appKey, id string, includePayload bool) (*EventNotification, error) {
	body := map[string]any{"appKey": appKey, "notificationId": id, "includePayload": includePayload}
	var notification EventNotification
	_, err := c.requestEvent(ctx, appKey, eventGetTarget, eventNotificationPath, body, &notification)
	if err != nil {
		return nil, err
	}
	if notification.AppKey != appKey || notification.NotificationID != id {
		return nil, fmt.Errorf("无效的事件通知响应")
	}
	if !includePayload {
		notification.PayloadText = nil
		notification.PayloadHash = nil
		for i := range notification.Attempts {
			notification.Attempts[i].ResponseBodyPreview = nil
		}
	}
	return &notification, nil
}

// RetryEventNotification uses the count observed by the operator as the server's compare-and-set precondition.
func (c *Client) RetryEventNotification(ctx context.Context, appKey, id, reason string, expectedCount int64, processing bool) (*EventNotificationState, error) {
	body := map[string]any{"appKey": appKey, "notificationId": id, "action": "RETRY", "reason": reason}
	if processing {
		body["expectedProcessAttemptCount"] = expectedCount
	} else {
		body["expectedAttemptCount"] = expectedCount
	}
	var receipt EventNotificationState
	_, err := c.requestEvent(ctx, appKey, "MakeService.StatusResource", eventNotificationPath, body, &receipt)
	if err != nil {
		return nil, err
	}
	if receipt.NotificationID != id || receipt.Status == "" {
		return nil, fmt.Errorf("无效的事件重试响应")
	}
	return &receipt, nil
}

func (c *Client) eventClient() *Client {
	// Event diagnostics and callback settings can contain credentials or business data.
	client := c.secretClient()
	httpClient := *client.httpClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return errEventRedirect }
	client.httpClient = &httpClient
	return client
}

func (c *Client) requestEvent(ctx context.Context, appKey, target, path string, body, data any) (*EventPagination, error) {
	var result struct {
		Code       int              `json:"code"`
		Message    string           `json:"msg"`
		Data       json.RawMessage  `json:"data"`
		Pagination *EventPagination `json:"pagination"`
	}
	client := c.ForApp(appKey).eventClient()
	if err := client.requestContext(ctx, http.MethodPost, target, path, body, &result); err != nil {
		if errors.Is(err, errEventRedirect) {
			return nil, errEventRedirect
		}
		return nil, err
	}
	switch result.Code {
	case http.StatusUnauthorized:
		return nil, authFailedErr(result.Code, result.Message)
	case http.StatusOK:
	default:
		var detail struct {
			ErrorCode string `json:"errorCode"`
		}
		_ = json.Unmarshal(result.Data, &detail)
		if detail.ErrorCode != "" {
			if detail.ErrorCode == "EVENT_CALLBACK_SECRET_WRITE_FORBIDDEN" {
				return nil, fmt.Errorf("API 错误 [%d %s]: %s。需要当前应用的 secret.variable.write 权限", result.Code, detail.ErrorCode, result.Message)
			}
			return nil, fmt.Errorf("API 错误 [%d %s]: %s", result.Code, detail.ErrorCode, result.Message)
		}
		return nil, writeStatusErr(result.Code, result.Message, result.Data)
	}
	if len(result.Data) == 0 || bytes.Equal(result.Data, []byte("null")) {
		return nil, fmt.Errorf("无效的事件响应: 缺少 data")
	}
	if err := json.Unmarshal(result.Data, data); err != nil {
		return nil, fmt.Errorf("无效的事件响应: %w", err)
	}
	if target == eventListTarget && (result.Pagination == nil || result.Pagination.Page < 1 ||
		result.Pagination.Size < 1 || result.Pagination.Total < 0) {
		return nil, fmt.Errorf("无效的事件列表响应: 缺少有效分页")
	}
	return result.Pagination, nil
}
