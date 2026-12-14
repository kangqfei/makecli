/**
 * [INPUT]: 依赖 Client.requestEvent 和密钥错误脱敏
 * [OUTPUT]: 提供事件组创建、修改、删除及其回执类型
 * [POS]: internal/api 的 Change 事件组写接口，透传幂等 ID、配置版本及移除确认
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package api

import (
	"context"
	"encoding/json"
	"fmt"
)

type EventSubscriptionSelection struct {
	EntityKey  string   `json:"entityKey"`
	EventTypes []string `json:"eventTypes"`
}

type EventSubscriptionChanges struct {
	Name               *string                       `json:"name,omitempty"`
	Callback           *EventCallbackChange          `json:"callback,omitempty"`
	EventSubscriptions *[]EventSubscriptionSelection `json:"eventSubscriptions,omitempty"`
}

type EventCallbackChange struct {
	URL               *string         `json:"url,omitempty"`
	VerificationToken *string         `json:"verificationToken,omitempty"`
	EncryptKey        json.RawMessage `json:"encryptKey,omitempty"`
}

type EventSubscriptionReceipt struct {
	ID            string `json:"subscriptionId"`
	ConfigVersion string `json:"configVersion"`
	Deleted       bool   `json:"deleted,omitempty"`
}

func (c *Client) CreateEventSubscription(ctx context.Context, appKey, requestID string, config EventSubscriptionChanges) (*EventSubscriptionReceipt, error) {
	body := struct {
		AppKey          string `json:"appKey"`
		ClientRequestID string `json:"clientRequestId"`
		Schema          string `json:"schema"`
		EventSubscriptionChanges
	}{appKey, requestID, "1.0", config}
	return c.writeEventSubscription(ctx, appKey, "MakeService.CreateResource", "", body, config.Callback)
}

func (c *Client) UpdateEventSubscription(ctx context.Context, appKey, id, version, requestID string, changes EventSubscriptionChanges, removed []string) (*EventSubscriptionReceipt, error) {
	body := struct {
		AppKey          string                   `json:"appKey"`
		SubscriptionID  string                   `json:"subscriptionId"`
		ExpectedVersion string                   `json:"expectedVersion"`
		ClientRequestID string                   `json:"clientRequestId"`
		Changes         EventSubscriptionChanges `json:"changes"`
		ConfirmRemoved  []string                 `json:"confirmRemoved,omitempty"`
	}{appKey, id, version, requestID, changes, removed}
	return c.writeEventSubscription(ctx, appKey, "MakeService.UpdateResource", id, body, changes.Callback)
}

func (c *Client) DeleteEventSubscription(ctx context.Context, appKey, id, version string) (*EventSubscriptionReceipt, error) {
	body := map[string]string{"appKey": appKey, "subscriptionId": id, "expectedVersion": version}
	receipt, err := c.writeEventSubscription(ctx, appKey, "MakeService.DeleteResource", id, body, nil)
	if err != nil {
		return nil, err
	}
	if !receipt.Deleted {
		return nil, fmt.Errorf("无效的事件组删除回执")
	}
	return receipt, nil
}

func (c *Client) writeEventSubscription(ctx context.Context, appKey, target, id string, body any, callback *EventCallbackChange) (*EventSubscriptionReceipt, error) {
	var receipt EventSubscriptionReceipt
	_, err := c.requestEvent(ctx, appKey, target, eventSubscriptionPath, body, &receipt)
	if err != nil {
		if callback != nil {
			var encryptKey string
			_ = json.Unmarshal(callback.EncryptKey, &encryptKey)
			first, second := &encryptKey, callback.VerificationToken
			if second != nil && len(*second) > len(*first) {
				first, second = second, first
			}
			err = redactSecretError(redactSecretError(err, first), second)
		}
		return nil, err
	}
	if receipt.ID == "" || receipt.ConfigVersion == "" || (id != "" && receipt.ID != id) {
		return nil, fmt.Errorf("无效的事件组写入回执")
	}
	return &receipt, nil
}
