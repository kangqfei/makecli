/**
 * [INPUT]: 依赖 Change 客户端和本地 HTTP 测试服务
 * [OUTPUT]: 验证事件接口的鉴权调试脱敏和重定向处理
 * [POS]: internal/api 的 Change 请求安全回归测试
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEventDebugRedactsCredentialHeaders(t *testing.T) {
	const access = "event-test-bearer"
	const cookie = "event-test-cookie"
	for _, mode := range []struct {
		name   string
		format DebugFormat
	}{{"text", DebugText}, {"json", DebugJSON}} {
		t.Run(mode.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+access {
					t.Error("request must still carry the original access token")
				}
				http.SetCookie(w, &http.Cookie{Name: "session", Value: cookie})
				_, _ = io.WriteString(w, `{"code":200,"data":{"appKey":"demo","objects":[]}}`)
			}))
			defer srv.Close()
			var debug bytes.Buffer
			client := New(srv.URL, access)
			client.debug = &debugSink{w: &debug, format: mode.format}
			if _, err := client.GetEventCatalog(t.Context(), "demo"); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(debug.String(), access) || strings.Contains(debug.String(), cookie) {
				t.Error("event debug output exposed a credential header")
			}
			if !strings.Contains(debug.String(), "/change/v1/event-catalog") {
				t.Error("debug output should retain the request route")
			}
		})
	}
}

func TestEventSubscriptionWriteDoesNotFollowRedirect(t *testing.T) {
	var forwarded atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forwarded.Add(1)
		_, _ = io.WriteString(w, `{"code":200,"data":{"subscriptionId":"sub-1","configVersion":"1"}}`)
	}))
	defer destination.Close()
	configured := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer configured.Close()
	token := strings.Repeat("T", 32)
	client := New(configured.URL, "test-access")
	_, err := client.CreateEventSubscription(t.Context(), "demo", "create-1",
		EventSubscriptionChanges{Callback: &EventCallbackChange{VerificationToken: &token}})
	if err == nil || !strings.Contains(err.Error(), "重定向") || forwarded.Load() != 0 {
		t.Errorf("expected a redirect error with zero forwarded requests, got %v, forwarded = %d", err, forwarded.Load())
	}
}
