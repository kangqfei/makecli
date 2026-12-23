/**
 * [INPUT]: 依赖 internal/config（LoadConfig）、internal/api（New/WithHeaders/InspectJWTTimeClaims/CheckTokenExpired）、cmd/client（resolveAccessToken/metaServerURL/resolveContext/cmdNow/tokenSource 常量/EnvAccessToken）、cmd/output（outputJSON/resolveOutputFormat/writeJSON）、fmt、os、time
 * [OUTPUT]: 对外提供 newConfigureVerifyCmd 函数；包内 renewTokenHint 按 token 来源与 context/profile 统一给换 token 指引
 * [POS]: cmd/configure 的 verify 子命令，token 走 resolveAccessToken 取值链（结果带 source 字段），与 resolveProfile / 传输层共用 InspectJWTTimeClaims + CheckTokenExpired 本地 exp fail-closed 判定 + 在线验证 token 有效性并输出 profile 状态
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"fmt"
	"os"
	"time"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/config"
	"github.com/spf13/cobra"
)

func newConfigureVerifyCmd() *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:          "verify",
		Short:        "Verify that the current profile has a valid token",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := runConfigureVerify(output)
			if err != nil {
				return err
			}
			if !r.Valid {
				os.Exit(1)
			}
			return nil
		},
	}

	addOutputFlag(cmd, &output)
	return cmd
}

// verifyResult 承载验证结果，复用于 table 和 JSON 输出
type verifyResult struct {
	Profile       string `json:"profile"`
	Valid         bool   `json:"valid"`
	Source        string `json:"source"`
	Token         string `json:"token"`
	IssuedAt      string `json:"issued_at"`
	ExpiresAt     string `json:"expires_at"`
	MetaServerURL string `json:"meta_server_url"`
	TenantID      string `json:"tenant_id"`
	OperatorID    string `json:"operator_id"`
	Message       string `json:"message"`
}

func runConfigureVerify(output string) (*verifyResult, error) {
	output, err := resolveOutputFormat(output)
	if err != nil {
		return nil, err
	}

	result := verifyResult{Profile: Profile}

	// 取 token：flag > env > credentials（resolveAccessToken 唯一链），来源随结果输出
	token, source, err := resolveAccessToken()
	if err != nil {
		return nil, err
	}
	result.Source = source

	// 加载配置（meta-server-url / tenant / operator）
	cfg, err := config.LoadConfig()
	if err != nil {
		return nil, err
	}
	cp := cfg[Profile]
	if cp.MetaServerURL != "" {
		result.MetaServerURL = api.SanitizeURLString(cp.MetaServerURL)
	}
	result.TenantID = cp.XTenantID
	result.OperatorID = cp.OperatorID

	// 检查 token 是否存在
	if token == "" {
		result.Message = "token not configured"
		outputVerifyResult(&result, output)
		return &result, nil
	}
	result.Token = mask(token)

	// JWT 格式校验
	if err := validateJWT(token); err != nil {
		result.Message = "token invalid (malformed JWT)"
		outputVerifyResult(&result, output)
		return &result, nil
	}

	// 本地 exp 判定（fail-closed）：与 resolveProfile / 传输层共用同一 InspectJWTTimeClaims + CheckTokenExpired 判定；
	// 已过期或显式 exp 畸形时不触网直接判无效，无 exp claim 时不下本地结论交给在线验证（如永不过期 PAT）。
	if claims, ok := api.InspectJWTTimeClaims(token); ok {
		if claims.HasIssuedAt {
			result.IssuedAt = claims.IssuedAt.Format(time.RFC3339)
		}
		if claims.HasExp && !claims.ExpMalformed {
			result.ExpiresAt = claims.ExpiresAt.Format(time.RFC3339)
		}
		if err := api.CheckTokenExpired(token, cmdNow()); err != nil {
			if claims.ExpMalformed {
				result.Message = "token invalid (malformed exp claim). " + renewTokenHint(source)
			} else {
				result.Message = "token expired. " + renewTokenHint(source)
			}
			outputVerifyResult(&result, output)
			return &result, nil
		}
	}

	// 在线验证：调用 app list(page=1, size=1)；server 走 metaServerURL 取值链
	_, c, err := resolveContext()
	if err != nil {
		return nil, err
	}
	server := metaServerURL(cp, c)
	expectedServer := firstNonEmpty(cp.MetaServerURL, c.MetaServerURL)
	overridden := MetaServerURL != "" || os.Getenv(EnvMetaServerURL) != ""
	headers := map[string]string{}
	if result.TenantID != "" {
		headers["X-Tenant-ID"] = result.TenantID
	}
	if result.OperatorID != "" {
		headers["X-Operator-ID"] = result.OperatorID
	}

	client := buildProfileClient(server, expectedServer, token, source, overridden, headers)
	_, _, err = client.ListApps(1, 1, "")
	if err != nil {
		result.Message = fmt.Sprintf("token invalid (%s)", err)
		outputVerifyResult(&result, output)
		return &result, nil
	}

	result.Valid = true
	result.Message = "ok"
	outputVerifyResult(&result, output)
	return &result, nil
}

func outputVerifyResult(r *verifyResult, output string) {
	switch {
	case output == outputJSON:
		_ = writeJSON(r)
	case r.Valid:
		fmt.Printf("Profile [%s]: ok\n", r.Profile)
	default:
		fmt.Printf("Profile [%s]: %s\n", r.Profile, r.Message)
		fmt.Fprintf(os.Stderr, "\n%s\n", renewTokenHint(r.Source))
	}
}

// renewTokenHint 按 token 来源给出换 token 的 next-step：来自 credentials 文件时复用统一 login 示例
// （保留显式/非默认 --context 与当前 --profile）；来自 flag / env 时提醒更换或撤掉覆盖值本身。
func renewTokenHint(source string) string {
	return authRecoveryHintForSource(source)
}
