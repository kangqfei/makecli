/**
 * [INPUT]: internal/oauth 设备授权与 HTTPS 端点发现、internal/config 凭证管理、共享 resolveContext
 * [OUTPUT]: newLoginCmd 和 runLogin，供 login 和 whoami 共用设备授权与授权码回退
 * [POS]: 按授权端点优先选择设备授权，成功后仅更新目标 profile 的 access_token
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/qfeius/makecli/internal/config"
	"github.com/qfeius/makecli/internal/oauth"
	"github.com/spf13/cobra"
)

// ---------------------------------- make preset ----------------------------------

const (
	authBusinessType = "make"
	authScope        = "make:resources"
	// 对应授权服务 oauth2.device-authorization.clients.make 的公开客户端。
	deviceClientID      = "zscli_14821ddffe6b0d0a"
	defaultLoginTimeout = 10 * time.Minute
)

// openBrowserFunc 为包级可打桩变量，单测替换以免真浏览器（参照 deploy.go gitPushFunc 模式）。
var openBrowserFunc = oauth.OpenBrowser

var loginHTTPClient = &http.Client{Timeout: 30 * time.Second}

// authMetadataURL 把身份服务器基址拼成 .well-known 元数据地址。
func authMetadataURL(authBase string) string {
	return strings.TrimRight(authBase, "/") + "/.well-known/oauth-authorization-server/" + authBusinessType
}

// ---------------------------------- 命令 ----------------------------------

func newLoginCmd() *cobra.Command {
	var timeout time.Duration
	var noOpenBrowser bool

	cmd := &cobra.Command{
		Use:          "login",
		Short:        "Log in via device authorization or browser callback and save the access token",
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runLogin(os.Stdout, timeout, noOpenBrowser)
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", defaultLoginTimeout, "authorization timeout")
	cmd.Flags().BoolVar(&noOpenBrowser, "no-open-browser", false, "print the authorization URL instead of opening a browser")
	return cmd
}

type loginSession struct {
	out           io.Writer
	client        *http.Client
	meta          *oauth.ServerMetadata
	resource      string
	noOpenBrowser bool
}

// login 和 whoami 共用端点发现、授权选择与凭证保存。
func runLogin(out io.Writer, timeout time.Duration, noOpenBrowser bool) error {
	if err := config.ValidateProfileName(Profile); err != nil {
		return err
	}

	if timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(interrupted, timeout)
	defer cancel()

	cfg, err := config.LoadConfig()
	if err != nil {
		return err
	}
	_, c, err := resolveContext()
	if err != nil {
		return err
	}
	// 身份服务器基址：profile 的 auth-server-url 覆盖当前 context preset
	authBase := firstNonEmpty(cfg[Profile].AuthServerURL, c.AuthServerURL)

	meta, err := oauth.Discover(ctx, loginHTTPClient, authMetadataURL(authBase))
	if err != nil {
		return err
	}
	// resource 是服务端固定的业务受众，不跟随 API 请求的自定义代理地址。
	session := loginSession{out: out, client: loginHTTPClient, meta: meta, resource: c.MetaServerURL, noOpenBrowser: noOpenBrowser}
	token, err := session.authorize(ctx)
	if err != nil {
		return err
	}

	creds, err := config.Load()
	if err != nil {
		return err
	}
	p := creds[Profile]
	p.AccessToken = token.AccessToken
	creds[Profile] = p
	if err := config.Save(creds); err != nil {
		return err
	}

	path, _ := config.CredentialsPath()
	_, _ = fmt.Fprintf(out, "\nLogin succeeded for profile [%s].\n", Profile)
	_, _ = fmt.Fprintf(out, "Access token saved to %s\n", path)
	if !token.Expiry.IsZero() {
		_, _ = fmt.Fprintf(out, "Access token expires at: %s\n", token.Expiry.Format(time.RFC3339))
	}
	return nil
}

func (s loginSession) authorize(ctx context.Context) (*oauth.Token, error) {
	// 部分环境声明了 device_code 却未为 Make 发布端点。只在发现阶段选择流程。
	if s.meta.DeviceAuthorizationEndpoint == "" {
		_, _ = fmt.Fprintln(s.out, "当前授权服务未提供设备授权，使用浏览器回调登录。")
		return s.authorizationCode(ctx)
	}
	_, _ = fmt.Fprintln(s.out, "正在发起 Make CLI 设备授权...")
	grant, err := oauth.StartDeviceAuthorization(ctx, s.client, s.meta.DeviceAuthorizationEndpoint, oauth.DeviceRequest{
		ClientID: deviceClientID, Scope: authScope, Resource: s.resource,
	})
	if err != nil {
		return nil, err
	}
	s.showLoginURL(grant.VerificationURIComplete)
	return grant.PollToken(ctx, s.client, s.meta.TokenEndpoint, deviceClientID)
}

func (s loginSession) authorizationCode(ctx context.Context) (*oauth.Token, error) {
	meta, httpClient := s.meta, s.client
	if meta.RegistrationEndpoint == "" {
		return nil, fmt.Errorf("authorization server does not advertise registration_endpoint; a fixed client_id is required")
	}

	// 先起回调 server 拿动态端口，redirectURL 要带进注册与授权 URL。
	callback, redirectURL, err := oauth.StartCallbackServer()
	if err != nil {
		return nil, err
	}
	defer callback.Close()

	registration, err := oauth.RegisterClient(ctx, httpClient, meta.RegistrationEndpoint, oauth.ClientRegistrationRequest{
		ClientName:    "makecli",
		RedirectURIs:  []string{redirectURL},
		GrantTypes:    []string{"authorization_code"},
		ResponseTypes: []string{"code"},
	})
	if err != nil {
		return nil, err
	}

	verifier, err := oauth.NewCodeVerifier(nil)
	if err != nil {
		return nil, err
	}
	state, err := oauth.NewState(nil)
	if err != nil {
		return nil, err
	}

	authURL, err := oauth.BuildAuthorizationURL(oauth.AuthorizationRequest{
		AuthorizationEndpoint: meta.AuthorizationEndpoint,
		BusinessType:          authBusinessType,
		ClientID:              registration.ClientID,
		RedirectURL:           redirectURL,
		Scopes:                []string{authScope},
		State:                 state,
		CodeChallenge:         oauth.S256Challenge(verifier),
	})
	if err != nil {
		return nil, err
	}

	s.showLoginURL(authURL)
	code, err := callback.Wait(ctx, state)
	if err != nil {
		return nil, err
	}

	_, _ = fmt.Fprintln(s.out, "已收到授权确认，正在校验并换取访问令牌...")

	return oauth.ExchangeAuthorizationCode(ctx, httpClient, oauth.TokenExchangeRequest{
		TokenEndpoint: meta.TokenEndpoint,
		ClientID:      registration.ClientID,
		Code:          code,
		CodeVerifier:  verifier,
		RedirectURL:   redirectURL,
	})
}

func (s loginSession) showLoginURL(authURL string) {
	_, _ = fmt.Fprintf(s.out, "\n在浏览器中打开以下链接进行认证:\n\n  %s\n\n", authURL)
	if !s.noOpenBrowser {
		if err := openBrowserFunc(authURL); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 自动打开浏览器失败，请手动复制上面的链接: %v\n", err)
		}
	}

	_, _ = fmt.Fprintln(s.out, "等待用户授权...")
}
