/**
 * [INPUT]: 依赖 event.go 的公共选项、输出帮助和 internal/api 的通知客户端
 * [OUTPUT]: 提供通知时间范围校验、列表及其事件类型和业务记录 ID、详情和单条人工重试
 * [POS]: cmd/event notification，正文预览由 --include-payload 显式请求
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

const eventRangeExample = "--event-time-from 2026-12-15T06:00:00Z --event-time-to 2026-12-15T06:30:00Z"

func validateEventRange(cmd *cobra.Command, filter api.EventNotificationFilter) error {
	hasFrom, hasTo := cmd.Flags().Changed("event-time-from"), cmd.Flags().Changed("event-time-to")
	if !hasFrom && !hasTo {
		return nil
	}
	if !hasFrom {
		return fmt.Errorf("缺少 --event-time-from，请同时指定起止时间。示例：%s", eventRangeExample)
	}
	if !hasTo {
		return fmt.Errorf("缺少 --event-time-to，请同时指定起止时间。示例：%s", eventRangeExample)
	}
	from, err := time.Parse(time.RFC3339, filter.EventTimeFrom)
	if err != nil {
		return fmt.Errorf("--event-time-from 必须是 RFC3339 时间。示例：%s", eventRangeExample)
	}
	to, err := time.Parse(time.RFC3339, filter.EventTimeTo)
	if err != nil {
		return fmt.Errorf("--event-time-to 必须是 RFC3339 时间。示例：%s", eventRangeExample)
	}
	if !from.Before(to) {
		return fmt.Errorf("--event-time-from 必须早于 --event-time-to。示例：%s", eventRangeExample)
	}
	return nil
}

func newEventNotificationListCmd() *cobra.Command {
	var opts eventListOptions
	var filter api.EventNotificationFilter
	cmd := &cobra.Command{
		Use: "list", Short: "List event notifications in an app", Args: cobra.NoArgs, SilenceUsage: true,
		Example: "  makecli event notification list --app visit_app\n  makecli event notification list --app visit_app " + eventRangeExample,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateEventRange(cmd, filter); err != nil {
				return err
			}
			appKey, client, output, err := opts.client(cmd.Context())
			if err != nil {
				return err
			}
			items, page, err := client.ListEventNotifications(cmd.Context(), appKey, filter, opts.page, opts.size)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if output == outputJSON {
				return writeEventPage(w, items, len(items), page)
			}
			rows := make([][]string, 0, len(items))
			for i := range items {
				item := &items[i]
				rows = append(rows, []string{
					item.NotificationID, item.EntityKey, eventNotificationTypeLabel(item.EventType), item.RecordID,
					item.SubscriptionName, item.Status, item.EventTime,
				})
			}
			return writeEventList(w, "event notifications", page.Total,
				[]any{"NOTIFICATION ID", "OBJECT", "EVENT", "RECORD ID", "SUBSCRIPTION", "STATUS", "EVENT TIME"}, rows)
		},
	}
	opts.addFlags(cmd)
	cmd.Flags().StringVar(&filter.SubscriptionID, "subscription-id", "", "filter by event subscription ID")
	cmd.Flags().StringVar(&filter.EntityKey, "entity", "", "filter by object key")
	cmd.Flags().StringVar(&filter.RecordID, "record-id", "", "filter by business record ID")
	cmd.Flags().StringVar(&filter.NotificationID, "notification-id", "", "filter by notification ID")
	cmd.Flags().StringVar(&filter.EventID, "event-id", "", "filter by event ID")
	cmd.Flags().StringSliceVar(&filter.Statuses, "status", nil, "filter by status (e.g. BLOCKED,PROCESS_BLOCKED)")
	cmd.Flags().StringVar(&filter.EventTimeFrom, "event-time-from", "", "inclusive start (RFC3339); requires --event-time-to and must be earlier")
	cmd.Flags().StringVar(&filter.EventTimeTo, "event-time-to", "", "exclusive end (RFC3339); requires --event-time-from")
	return cmd
}

func eventNotificationTypeLabel(eventType string) string {
	switch eventType {
	case "make.record.created":
		return "Created"
	case "make.record.updated":
		return "Updated"
	case "make.record.deleted":
		return "Deleted"
	default:
		return eventType
	}
}

func newEventNotificationGetCmd() *cobra.Command {
	var opts eventOptions
	var includePayload bool
	cmd := &cobra.Command{
		Use: "get <notification-id>", Short: "Show delivery status and attempts for a notification", Args: cobra.ExactArgs(1), SilenceUsage: true,
		Example: "  makecli event notification get <notification-id> --app visit_app",
		RunE: func(cmd *cobra.Command, args []string) error {
			appKey, client, output, err := opts.client(cmd.Context())
			if err != nil {
				return err
			}
			notification, err := client.GetEventNotification(cmd.Context(), appKey, args[0], includePayload)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if output == outputJSON {
				return writeJSONTo(w, map[string]any{"data": notification})
			}
			return writeEventNotification(w, notification)
		},
	}
	opts.addFlags(cmd)
	cmd.Flags().BoolVar(&includePayload, "include-payload", false, "include the stored request body and available response previews")
	return cmd
}

func newEventNotificationRetryCmd() *cobra.Command {
	const deliveryFlag = "expected-attempt-count"
	const processFlag = "expected-process-attempt-count"
	var opts eventOptions
	var reason string
	var deliveryCount, processCount int64
	cmd := &cobra.Command{
		Use: "retry <notification-id>", Short: "Schedule a manual retry for a failed notification", Args: cobra.ExactArgs(1), SilenceUsage: true,
		Long:    "Schedule a retry for a failed notification using its observed attempt count. Use --expected-attempt-count for BLOCKED or --expected-process-attempt-count for PROCESS_BLOCKED.",
		Example: "  makecli event notification retry <notification-id> --app visit_app --expected-attempt-count 3 --reason 'Receiver recovered'",
		RunE: func(cmd *cobra.Command, args []string) error {
			processing := cmd.Flags().Changed(processFlag)
			if processing == cmd.Flags().Changed(deliveryFlag) || deliveryCount < 0 || processCount < 0 {
				return fmt.Errorf("specify exactly one of --%s or --%s with a non-negative count", deliveryFlag, processFlag)
			}
			if strings.TrimSpace(reason) == "" {
				return fmt.Errorf("--reason must not be blank")
			}
			appKey, client, output, err := opts.client(cmd.Context())
			if err != nil {
				return err
			}
			count := deliveryCount
			if processing {
				count = processCount
			}
			receipt, err := client.RetryEventNotification(cmd.Context(), appKey, args[0], reason, count, processing)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if output == outputJSON {
				return writeJSONTo(w, map[string]any{"data": receipt})
			}
			if _, err := fmt.Fprintf(w, "Retry scheduled for %s.\n", receipt.NotificationID); err != nil {
				return err
			}
			return writeEventFields(w, [][2]string{{"Status", receipt.Status}, {"Next retry at", receipt.NextRetryAt}})
		},
	}
	opts.addFlags(cmd)
	cmd.Flags().StringVar(&reason, "reason", "", "reason for the manual retry (required)")
	_ = cmd.MarkFlagRequired("reason")
	cmd.Flags().Int64Var(&deliveryCount, deliveryFlag, 0, "observed attemptCount for a delivery failure")
	cmd.Flags().Int64Var(&processCount, processFlag, 0, "observed processAttemptCount for a processing failure")
	return cmd
}

func writeEventNotification(w io.Writer, notice *api.EventNotification) error {
	lastError := ""
	if notice.LastError != nil {
		lastError = notice.LastError.Code
	}
	if err := writeEventFields(w, [][2]string{
		{"Notification ID", notice.NotificationID}, {"Status", notice.Status}, {"App", notice.AppKey},
		{"Subscription", notice.SubscriptionName}, {"Subscription ID", notice.SubscriptionID},
		{"Object", notice.EntityKey}, {"Event", notice.EventType}, {"Record ID", notice.RecordID},
		{"Event ID", notice.EventID}, {"Sequence", notice.Seq}, {"Event time", notice.EventTime},
		{"Last attempt at", notice.LastAttemptAt}, {"Next retry at", notice.NextRetryAt},
		{"Last error", lastError}, {"Can retry", fmt.Sprint(notice.CanRetry)},
		{"Attempt count", fmt.Sprint(notice.AttemptCount)}, {"Process attempt count", fmt.Sprint(notice.ProcessAttemptCount)},
	}); err != nil {
		return err
	}
	for i := len(notice.Attempts) - 1; i >= 0; i-- {
		if err := writeEventAttempt(w, notice.Attempts[i]); err != nil {
			return err
		}
	}
	if notice.PayloadText != nil {
		return writeEventBody(w, "Request payload", *notice.PayloadText)
	}
	return nil
}

func writeEventAttempt(w io.Writer, attempt api.EventDeliveryAttempt) error {
	if _, err := fmt.Fprintf(w, "\nAttempt %d %s\n", attempt.AttemptNo, attempt.Phase); err != nil {
		return err
	}
	result, duration, errorCode := "", "", ""
	if attempt.HTTPStatus != nil {
		result = fmt.Sprintf("HTTP %d", *attempt.HTTPStatus)
	}
	if attempt.DurationMS != nil {
		duration = fmt.Sprintf("%d ms", *attempt.DurationMS)
	}
	if attempt.Error != nil {
		errorCode = attempt.Error.Code
	}
	if err := writeEventFields(w, [][2]string{
		{"Result", result}, {"Duration", duration}, {"Error", errorCode},
		{"Target URL", attempt.TargetURL}, {"Started at", attempt.StartedAt},
	}); err != nil {
		return err
	}
	if len(attempt.ResponseHeaders) > 0 {
		if _, err := fmt.Fprintln(w, "Response headers:"); err != nil {
			return err
		}
		for _, name := range slices.Sorted(maps.Keys(attempt.ResponseHeaders)) {
			if _, err := fmt.Fprintf(w, "  %s: %s\n", name, attempt.ResponseHeaders[name]); err != nil {
				return err
			}
		}
	}
	if attempt.ResponseBodyPreview != nil {
		return writeEventBody(w, "Response preview", *attempt.ResponseBodyPreview)
	}
	return nil
}

func writeEventBody(w io.Writer, label, body string) error {
	var formatted bytes.Buffer
	if err := json.Indent(&formatted, []byte(body), "", "  "); err != nil {
		_, err := fmt.Fprintf(w, "%s:\n%q\n", label, body)
		return err
	}
	_, err := fmt.Fprintf(w, "%s:\n%s\n", label, formatted.Bytes())
	return err
}
