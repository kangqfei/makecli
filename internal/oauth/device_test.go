/**
 * [INPUT]: httptest 授权服务、可控的轮询等待函数
 * [OUTPUT]: 覆盖设备授权表单、授权结果、限流、取消、命令超时、会话过期和错误脱敏
 * [POS]: internal/oauth 设备授权协议测试
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package oauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestDevicePoll(t *testing.T) {
	var waits []time.Duration
	n := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("X-Make-Source") != "cli" || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Error("wrong token request")
		}
		want := url.Values{"client_id": {"public"}, "device_code": {"private"}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}}
		if err := r.ParseForm(); err != nil || !reflect.DeepEqual(r.PostForm, want) {
			t.Error("unexpected device grant form")
		}
		n++
		switch n {
		case 1:
			w.WriteHeader(400)
			_, _ = fmt.Fprint(w, `{"error":"authorization_pending"}`)
		case 2:
			w.Header().Set("Retry-After", "15")
			w.WriteHeader(429)
			_, _ = fmt.Fprint(w, `{"error":"slow_down"}`)
		case 3:
			w.WriteHeader(400)
			_, _ = fmt.Fprint(w, `{"error":"slow_down"}`)
		default:
			_, _ = fmt.Fprint(w, `{"access_token":"access","refresh_token":"refresh","expires_in":3600,"token_type":"Bearer"}`)
		}
	}))
	defer srv.Close()
	grant := DeviceAuthorization{DeviceCode: "private", ExpiresAt: time.Now().Add(time.Minute)}
	token, err := grant.poll(t.Context(), srv.Client(), srv.URL, "public", func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		if len(waits) > 4 {
			return errors.New("too many attempts")
		}
		return nil
	})
	if err != nil || token.AccessToken != "access" || token.RefreshToken != "refresh" || token.Expiry.IsZero() {
		t.Fatalf("bad token response: %v", err)
	}
	if !slices.Equal(waits, []time.Duration{6 * time.Second, 6 * time.Second, 15 * time.Second, 20 * time.Second}) {
		t.Errorf("waits %v", waits)
	}
}

func TestDeviceTerminalErrors(t *testing.T) {
	for _, code := range []string{"access_denied", "expired_token", "invalid_grant", "invalid_client", "invalid_target", "invalid_scope", "server_error"} {
		t.Run(code, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(400)
				_, _ = fmt.Fprintf(w, `{"error":%q,"error_description":"private"}`, code)
			}))
			defer srv.Close()
			grant := DeviceAuthorization{DeviceCode: "private", ExpiresAt: time.Now().Add(time.Minute)}
			attempts := 0
			_, err := grant.poll(t.Context(), srv.Client(), srv.URL, "public", func(context.Context, time.Duration) error {
				attempts++
				if attempts > 1 {
					return errors.New("unexpected retry")
				}
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), code) || strings.Contains(err.Error(), "private") || attempts != 1 {
				t.Errorf("err=%v attempts=%d", err, attempts)
			}
		})
	}
}

func TestDeviceDeadline(t *testing.T) {
	grant := DeviceAuthorization{DeviceCode: "private", ExpiresAt: time.Now().Add(25 * time.Millisecond)}
	_, err := grant.PollToken(t.Context(), http.DefaultClient, "invalid", "public")
	if !errors.Is(err, context.DeadlineExceeded) || err.Error() != "device authorization expired" {
		t.Errorf("expiry: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	grant.ExpiresAt = time.Now().Add(time.Minute)
	_, err = grant.PollToken(ctx, http.DefaultClient, "invalid", "public")
	if !errors.Is(err, context.Canceled) || err.Error() != "device authorization canceled" {
		t.Errorf("cancel: %v", err)
	}
	timedOut, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	_, err = grant.PollToken(timedOut, http.DefaultClient, "invalid", "public")
	if !errors.Is(err, context.DeadlineExceeded) || err.Error() != "device authorization timed out" {
		t.Errorf("timeout: %v", err)
	}
}

func TestDeviceBadResponse(t *testing.T) {
	for _, body := range []string{
		`{"device_code":"private","verification_uri_complete":"file:///tmp/bad","expires_in":600}`,
		`{"device_code":"private","verification_uri_complete":"https://auth/device","expires_in":0}`,
		`{"device_code":"private","verification_uri":"https://auth/device","expires_in":600}`,
		`{"verification_uri_complete":"https://auth/device","expires_in":600}`,
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, body) }))
		_, err := StartDeviceAuthorization(t.Context(), srv.Client(), srv.URL, DeviceRequest{ClientID: "client", Scope: "scope", Resource: "resource"})
		srv.Close()
		if err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("unexpected result: %v", err)
		}
	}
}

type deviceTransportFunc func(*http.Request) (*http.Response, error)

func (f deviceTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	defer func() { _ = r.Body.Close() }()
	return f(r)
}

func TestDevicePollTimeoutBackoff(t *testing.T) {
	var waits []time.Duration
	client := &http.Client{Transport: deviceTransportFunc(func(*http.Request) (*http.Response, error) {
		switch len(waits) {
		case 1:
			return nil, context.DeadlineExceeded
		case 2:
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))}, nil
		case 3:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"access_token":"access"}`))}, nil
	})}
	grant := DeviceAuthorization{DeviceCode: "private", ExpiresAt: time.Now().Add(2 * time.Minute)}
	token, err := grant.poll(t.Context(), client, "https://auth.example/token", "public", func(_ context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		return nil
	})
	if err != nil || token.AccessToken != "access" || !slices.Equal(waits, []time.Duration{6 * time.Second, 12 * time.Second, 24 * time.Second, 48 * time.Second}) {
		t.Fatalf("waits=%v err=%v", waits, err)
	}
}

func TestDevicePollStopsOnCancelOrTransportFailure(t *testing.T) {
	failure := errors.New("transport failure")
	for _, want := range []error{context.Canceled, failure} {
		t.Run(want.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := &http.Client{Transport: deviceTransportFunc(func(*http.Request) (*http.Response, error) {
				if want == context.Canceled {
					cancel()
					return nil, context.DeadlineExceeded
				}
				return nil, failure
			})}
			grant := DeviceAuthorization{DeviceCode: "private", ExpiresAt: time.Now().Add(time.Minute)}
			attempts := 0
			_, err := grant.poll(ctx, client, "https://auth.example/token", "public", func(context.Context, time.Duration) error {
				attempts++
				if attempts > 1 {
					return errors.New("unexpected retry")
				}
				return nil
			})
			if !errors.Is(err, want) || attempts != 1 {
				t.Fatalf("attempts=%d err=%v", attempts, err)
			}
			if want == context.Canceled && err.Error() != "device authorization canceled" {
				t.Errorf("cancel during token request: %v", err)
			}
		})
	}
}
