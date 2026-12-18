// Package api: public automation configuration and execution-history requests.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

var errAutomationRedirect = errors.New("automation API redirected; check the Make backend address")

// Isolate redirect handling from other commands sharing the client's transport.
func (c *Client) automationClient() *Client {
	clone := *c
	h := *c.httpClient
	h.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errAutomationRedirect
	}
	clone.httpClient = &h
	return &clone
}

// GetAutomationAppContext applies the same redirect policy to the initial app lookup.
func (c *Client) GetAutomationAppContext(ctx context.Context, key string) (*App, error) {
	app, err := c.automationClient().GetAppContext(ctx, key)
	if errors.Is(err, errAutomationRedirect) {
		return nil, errAutomationRedirect
	}
	return app, err
}

// AutomationRequest accepts only the operations available to an app user.
func (c *Client) AutomationRequest(ctx context.Context, op, app string, body map[string]any) (json.RawMessage, error) {
	const meta = "/meta/v1/automation"
	var path, target string
	switch op {
	case "get", "create", "update", "status":
		path = meta
		target = "MakeService." + map[string]string{"get": "GetResource", "create": "CreateResource", "update": "UpdateResource", "status": "StatusResource"}[op]
	case "validate":
		path = "/meta/automation/validate"
	case "list":
		path = "/workflow/v1/automation/task/page"
	case "retry":
		path = "/workflow/v1/automation/run/retry"
	case "replay":
		path = "/workflow/v1/automation/trigger"
	case "runs", "run":
		path = "/workflow/v1/automation/runtime-log/run/" + map[string]string{"runs": "list", "run": "get"}[op]
	default:
		return nil, fmt.Errorf("unknown automation operation %q", op)
	}
	var res struct {
		Code       int
		Msg        string
		Data       json.RawMessage
		Pagination json.RawMessage
	}
	if err := c.automationClient().ForApp(app).requestContext(ctx, "POST", target, path, body, &res); err != nil {
		if errors.Is(err, errAutomationRedirect) {
			return nil, errAutomationRedirect
		}
		if op == "retry" || op == "replay" {
			return nil, fmt.Errorf("%w; if the result is uncertain, retry only with the same request ID", err)
		}
		return nil, err
	}
	if res.Code == 401 {
		return nil, authFailedErr(res.Code, res.Msg)
	}
	if res.Code != 200 {
		return nil, fmt.Errorf("automation %s: %s (%d)", op, res.Msg, res.Code)
	}
	switch op {
	case "get", "validate", "list", "runs", "run", "retry", "replay":
		if len(res.Data) == 0 || string(res.Data) == "null" {
			return nil, fmt.Errorf("automation %s: missing response data", op)
		}
	}
	if len(res.Pagination) > 0 && string(res.Pagination) != "null" {
		return json.Marshal(map[string]json.RawMessage{"data": res.Data, "pagination": res.Pagination})
	}
	return res.Data, nil
}
