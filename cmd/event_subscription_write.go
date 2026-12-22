/**
 * [INPUT]: 依赖 event.go、app secret 掩码输入、删除确认及 Change 客户端
 * [OUTPUT]: 提供事件组创建、修改、删除和凭据输入示例与超时重试指引
 * [POS]: cmd/event subscription 写命令，配置文件或内联 JSON 与回调凭据分别读取
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

const eventSubscriptionRetryHelp = `

If a request times out or the connection drops before you receive a result, rerun it
in the same Make context and app environment with the original --client-request-id,
arguments, configuration, and credentials. The command prints the ID if it generates one.`

const eventReceiverHelp = `

Use a trusted public HTTPS endpoint. The receiver must return HTTP 200 with
the original challenge in JSON within 3 seconds. With encryption, verify the
signature and decrypt both the address check and subsequent notifications
before checking the token. Confirm the receiver is ready before submitting.

Verification Token is required on creation. Encrypt Key is optional.
Set these on the subscription. No app secret or app deploy command is required.
Changing the receiving app requires separate authorization.
Use matching values on the receiver (32-128 printable ASCII characters each,
no spaces). Keep credentials out of --json, --data-json and shell history.
For --from-stdin, supply one JSON object via a secure pipe or private file:
  {"verificationToken":"<shared-token>","encryptKey":"<shared-key>"}
Omit encryptKey for an unencrypted creation. On update, omitted credentials
stay unchanged. To enable encryption on an existing subscription, supply
only {"encryptKey":"<shared-key>"}. Back up generated values securely.`

type eventSubscriptionWriteOptions struct {
	eventOptions
	file              string
	dataJSON          string
	requestID         string
	fromStdin         bool
	rotateToken       bool
	rotateEncryptKey  bool
	disableEncryption bool
}

func (o *eventSubscriptionWriteOptions) addFlags(cmd *cobra.Command) {
	o.eventOptions.addFlags(cmd)
	cmd.Flags().StringVar(&o.file, "json", "", "path to a JSON configuration file (without credentials)")
	cmd.Flags().StringVar(&o.dataJSON, "data-json", "", "inline JSON configuration object (without credentials)")
	cmd.Flags().StringVar(&o.requestID, "client-request-id", "", "idempotency key (generated when omitted)")
	cmd.Flags().BoolVar(&o.fromStdin, "from-stdin", false, "read a JSON object with verificationToken and/or encryptKey from stdin")
	cmd.MarkFlagsMutuallyExclusive("json", "data-json")
}

func newEventSubscriptionCreateCmd() *cobra.Command {
	var opts eventSubscriptionWriteOptions
	cmd := &cobra.Command{
		Use: "create", Short: "Create an event subscription", Args: cobra.NoArgs, SilenceUsage: true,
		Long: "Create an event subscription. Choose --json for a configuration file or --data-json for an inline JSON object. " +
			"Provide callback credentials separately. Use --appRole prod only when targeting the production environment." + eventReceiverHelp + eventSubscriptionRetryHelp + eventGuides(),
		Example: `  makecli event subscription create --app visit_app --json subscription.json
  makecli event subscription create --app visit_app --encrypt --json subscription.json
  makecli event subscription create --app visit_app --data-json '{
    "name":"Store visits",
    "callback":{"url":"https://receiver.example.com/events"},
    "eventSubscriptions":[
      {"entityKey":"visit","eventTypes":["make.record.created","make.record.updated"]},
      {"entityKey":"store","eventTypes":["make.record.created"]}
    ]
  }' --from-stdin < "$HOME/.config/make/visit-credentials.json"`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			appKey, client, output, err := opts.target()
			if err != nil {
				return err
			}
			requestID, err := eventClientRequestID(opts.requestID, cmd.Flags().Changed("client-request-id"))
			if err != nil {
				return err
			}
			config, err := opts.changes(cmd, true)
			if err != nil {
				return err
			}
			appKey, err = client.ResolveEventAppKey(cmd.Context(), appKey, opts.appRole)
			if err != nil {
				return err
			}
			if err := opts.reportGeneratedID(cmd.ErrOrStderr(), requestID); err != nil {
				return err
			}
			receipt, err := client.CreateEventSubscription(cmd.Context(), appKey, requestID, config)
			if err != nil {
				return fmt.Errorf("%w (--client-request-id %s)", err, requestID)
			}
			return writeEventSubscriptionReceipt(cmd.OutOrStdout(), output, "created", receipt)
		},
	}
	opts.addFlags(cmd)
	cmd.MarkFlagsOneRequired("json", "data-json")
	cmd.Flags().BoolVar(&opts.rotateEncryptKey, "encrypt", false, "prompt for an Encrypt Key as well as the Verification Token")
	cmd.MarkFlagsMutuallyExclusive("encrypt", "from-stdin")
	return cmd
}

func newEventSubscriptionUpdateCmd() *cobra.Command {
	var opts eventSubscriptionWriteOptions
	var version string
	var removed []string
	cmd := &cobra.Command{
		Use: "update <subscription-id>", Short: "Update an event subscription", Args: cobra.ExactArgs(1), SilenceUsage: true,
		Long: "Update selected subscription fields from --json or --data-json. Omit both when changing only credentials. " +
			"When setting eventSubscriptions, supply the complete desired list. Use --confirm-removed to confirm each removed object." +
			" Run makecli event subscription get first. Set ID to the subscription ID and use its current configVersion. " +
			"Confirm the destination before changing callback.url. Verification may send existing credentials to the new endpoint." +
			eventReceiverHelp + eventSubscriptionRetryHelp + "\nFor an update, also reuse the original --expected-version." + eventGuides(),
		Example: `  makecli event subscription update "$ID" --app visit_app --expected-version 1 --json changes.json
  makecli event subscription update "$ID" --app visit_app --expected-version 1 --data-json '{"name":"Store visits"}'
  makecli event subscription update "$ID" --app visit_app --expected-version 1 --confirm-removed store --data-json '{"eventSubscriptions":[{"entityKey":"visit","eventTypes":["make.record.updated"]}]}'
  makecli event subscription update "$ID" --app visit_app --expected-version 1 --from-stdin < "$HOME/.config/make/visit-credentials.json"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkEventExpectedVersion(version); err != nil {
				return err
			}
			appKey, client, output, err := opts.target()
			if err != nil {
				return err
			}
			requestID, err := eventClientRequestID(opts.requestID, cmd.Flags().Changed("client-request-id"))
			if err != nil {
				return err
			}
			changes, err := opts.changes(cmd, false)
			if err != nil {
				return err
			}
			appKey, err = client.ResolveEventAppKey(cmd.Context(), appKey, opts.appRole)
			if err != nil {
				return err
			}
			if err := opts.reportGeneratedID(cmd.ErrOrStderr(), requestID); err != nil {
				return err
			}
			receipt, err := client.UpdateEventSubscription(cmd.Context(), appKey, args[0], version, requestID, changes, removed)
			if err != nil {
				return fmt.Errorf("%w (--client-request-id %s)", err, requestID)
			}
			return writeEventSubscriptionReceipt(cmd.OutOrStdout(), output, "updated", receipt)
		},
	}
	opts.addFlags(cmd)
	addEventExpectedVersionFlag(cmd, &version)
	cmd.Flags().StringSliceVar(&removed, "confirm-removed", nil, "confirm the object keys removed by this update")
	cmd.Flags().BoolVar(&opts.rotateToken, "rotate-token", false, "prompt for a new Verification Token")
	cmd.Flags().BoolVar(&opts.rotateEncryptKey, "rotate-encrypt-key", false, "enable encryption or replace the Encrypt Key using a masked prompt")
	cmd.Flags().BoolVar(&opts.disableEncryption, "disable-encryption", false, "remove the configured Encrypt Key")
	cmd.MarkFlagsMutuallyExclusive("rotate-token", "from-stdin")
	cmd.MarkFlagsMutuallyExclusive("rotate-encrypt-key", "from-stdin")
	cmd.MarkFlagsMutuallyExclusive("rotate-encrypt-key", "disable-encryption")
	return cmd
}

func newEventSubscriptionDeleteCmd() *cobra.Command {
	var opts eventOptions
	var version string
	var yes bool
	cmd := &cobra.Command{
		Use: "delete <subscription-id>", Short: "Delete an event subscription", Args: cobra.ExactArgs(1), SilenceUsage: true,
		Example: "  makecli event subscription delete <subscription-id> --app visit_app --expected-version 2",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkEventExpectedVersion(version); err != nil {
				return err
			}
			appKey, client, output, err := opts.target()
			if err != nil {
				return err
			}
			if !yes {
				target := fmt.Sprintf("event subscription %q from app %q (%s)", args[0], appKey, opts.appRole)
				if err := confirmDeletionByTypingKey(args[0], target); err != nil {
					return err
				}
			}
			appKey, err = client.ResolveEventAppKey(cmd.Context(), appKey, opts.appRole)
			if err != nil {
				return err
			}
			receipt, err := client.DeleteEventSubscription(cmd.Context(), appKey, args[0], version)
			if err != nil {
				return err
			}
			return writeEventSubscriptionReceipt(cmd.OutOrStdout(), output, "deleted", receipt)
		},
	}
	opts.addFlags(cmd)
	addEventExpectedVersionFlag(cmd, &version)
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the deletion confirmation prompt")
	return cmd
}

func addEventExpectedVersionFlag(cmd *cobra.Command, version *string) {
	cmd.Flags().StringVar(version, "expected-version", "", "observed subscription configVersion (required)")
	_ = cmd.MarkFlagRequired("expected-version")
}

func checkEventExpectedVersion(version string) error {
	n, err := strconv.ParseInt(version, 10, 64)
	if err != nil || n < 1 || strconv.FormatInt(n, 10) != version {
		return fmt.Errorf("--expected-version must be a positive configVersion")
	}
	return nil
}

func eventClientRequestID(requestID string, supplied bool) (string, error) {
	if !supplied {
		return rand.Text(), nil
	}
	if strings.TrimSpace(requestID) == "" || len(utf16.Encode([]rune(requestID))) > 64 {
		return "", fmt.Errorf("--client-request-id must contain 1–64 characters and must not be blank")
	}
	return requestID, nil
}

func (o eventSubscriptionWriteOptions) reportGeneratedID(w io.Writer, requestID string) error {
	if o.requestID != "" {
		return nil
	}
	_, err := fmt.Fprintf(w, "Client request ID: %s\n", requestID)
	return err
}

// An omitted scope leaves selections nil. Explicit values pass through strict decoding.
type eventSubscriptionScopeInput struct {
	selections *[]api.EventSubscriptionSelection
}

func (input *eventSubscriptionScopeInput) UnmarshalJSON(data []byte) error {
	if err := decodeEventWriteJSON(bytes.NewReader(data), &input.selections); err != nil {
		return err
	}
	if input.selections == nil {
		return fmt.Errorf("eventSubscriptions must be an array. Use [] to remove all objects")
	}
	return nil
}

func (o eventSubscriptionWriteOptions) changes(cmd *cobra.Command, create bool) (api.EventSubscriptionChanges, error) {
	var config struct {
		Name     *string `json:"name"`
		Callback *struct {
			URL *string `json:"url"`
		} `json:"callback"`
		EventSubscriptions eventSubscriptionScopeInput `json:"eventSubscriptions"`
	}
	flag := "--json"
	var input io.Reader
	inline := cmd.Flags().Changed("data-json")
	if inline {
		flag = "--data-json"
		input = strings.NewReader(o.dataJSON)
	} else if o.file != "" {
		file, err := os.Open(o.file)
		if err != nil {
			return api.EventSubscriptionChanges{}, fmt.Errorf("%s: %w", flag, err)
		}
		defer func() { _ = file.Close() }()
		input = file
	}
	if input != nil {
		// Detect a top-level null without changing how existing files are decoded.
		decoded := &config
		err := decodeEventWriteJSON(input, &decoded)
		if inline && (err == io.EOF || (err == nil && decoded == nil)) {
			return api.EventSubscriptionChanges{}, fmt.Errorf("%s: expected a single JSON object", flag)
		}
		if err != nil {
			return api.EventSubscriptionChanges{}, fmt.Errorf("%s: %w", flag, err)
		}
	}
	var callback api.EventCallbackChange
	if config.Callback != nil {
		callback.URL = config.Callback.URL
	}
	selections := config.EventSubscriptions.selections
	if create && (callback.URL == nil || strings.TrimSpace(*callback.URL) == "" ||
		selections == nil || len(*selections) == 0) {
		return api.EventSubscriptionChanges{}, fmt.Errorf("%s must provide callback.url and at least one eventSubscriptions entry", flag)
	}
	if err := o.readCredentials(cmd, create, &callback); err != nil {
		return api.EventSubscriptionChanges{}, err
	}
	changes := api.EventSubscriptionChanges{Name: config.Name, EventSubscriptions: selections}
	if callback.URL != nil || callback.VerificationToken != nil || len(callback.EncryptKey) != 0 {
		changes.Callback = &callback
	}
	if changes.Name == nil && changes.Callback == nil && changes.EventSubscriptions == nil {
		return api.EventSubscriptionChanges{}, fmt.Errorf("provide at least one change in --json, --data-json, or the callback credential options")
	}
	return changes, nil
}

func (o eventSubscriptionWriteOptions) readCredentials(cmd *cobra.Command, create bool, callback *api.EventCallbackChange) error {
	if o.fromStdin {
		var credentials struct {
			Token      *string         `json:"verificationToken"`
			EncryptKey json.RawMessage `json:"encryptKey"`
		}
		input, err := readSecretStdin(cmd.InOrStdin(), "EVENT_CALLBACK_CREDENTIALS")
		if err != nil {
			return err
		}
		if err := decodeEventWriteJSON(strings.NewReader(input), &credentials); err != nil ||
			(credentials.Token == nil && len(credentials.EncryptKey) == 0) {
			return fmt.Errorf("--from-stdin requires a JSON object with verificationToken and/or encryptKey")
		}
		callback.VerificationToken = credentials.Token
		callback.EncryptKey = credentials.EncryptKey
	} else {
		if create || o.rotateToken {
			token, err := promptEventSecret(cmd, "Verification Token", "EVENT_VERIFICATION_TOKEN")
			if err != nil {
				return err
			}
			callback.VerificationToken = &token
		}
		if o.rotateEncryptKey {
			key, err := promptEventSecret(cmd, "Encrypt Key", "EVENT_ENCRYPT_KEY")
			if err != nil {
				return err
			}
			callback.EncryptKey, _ = json.Marshal(key)
		}
	}
	if create && callback.VerificationToken == nil {
		return fmt.Errorf("verificationToken is required when creating an event subscription")
	}
	if callback.VerificationToken != nil && !validEventSecret(*callback.VerificationToken) {
		return fmt.Errorf("verificationToken must be 32–128 printable ASCII characters without spaces")
	}
	if o.disableEncryption {
		if len(callback.EncryptKey) != 0 && !bytes.Equal(callback.EncryptKey, []byte("null")) {
			return fmt.Errorf("--disable-encryption conflicts with a new encryptKey")
		}
		callback.EncryptKey = json.RawMessage("null")
	}
	if len(callback.EncryptKey) != 0 {
		if bytes.Equal(callback.EncryptKey, []byte("null")) {
			if create {
				return fmt.Errorf("omit encryptKey to create an event subscription without encryption")
			}
		} else {
			var key string
			if err := json.Unmarshal(callback.EncryptKey, &key); err != nil || !validEventSecret(key) {
				return fmt.Errorf("encryptKey must be 32–128 printable ASCII characters without spaces")
			}
		}
	}
	return nil
}

func promptEventSecret(cmd *cobra.Command, label, name string) (string, error) {
	if _, err := fmt.Fprintln(cmd.ErrOrStderr(), label); err != nil {
		return "", err
	}
	return readAppSecret(cmd.InOrStdin(), cmd.ErrOrStderr(), name, false)
}

func validEventSecret(value string) bool {
	return len(value) >= 32 && len(value) <= 128 && strings.IndexFunc(value, func(ch rune) bool {
		return ch < '!' || ch > '~'
	}) < 0
}

func decodeEventWriteJSON(r io.Reader, value any) error {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return fmt.Errorf("expected a single JSON object")
	}
	return nil
}

func writeEventSubscriptionReceipt(w io.Writer, output, action string, receipt *api.EventSubscriptionReceipt) error {
	if output == outputJSON {
		return writeJSONTo(w, map[string]any{"data": receipt})
	}
	if _, err := fmt.Fprintf(w, "Event subscription %s.\n", action); err != nil {
		return err
	}
	return writeEventFields(w, [][2]string{{"Subscription ID", receipt.ID}, {"Config version", receipt.ConfigVersion}})
}
