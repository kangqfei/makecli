# Make CLI 设备授权优先

## 2026-12-17

- `login` 与 `whoami` 共用登录入口。优先使用 `device_authorization_endpoint`，仅缺少该端点时沿用动态注册、PKCE 和本机回调。两种流程均保留在 `cmd/login.go`。
- 设备授权使用公开客户端 `zscli_14821ddffe6b0d0a`、权限 `make:resources` 和当前 context 内置的 MetaServerURL。dev 客户端配置位于 `dev-contract-charts/common-organization-v2/nacos/common-organization-v2-dev.yaml`。
- OAuth 请求允许 HTTPS 重定向，拒绝降级到 HTTP。两种流程均打印授权链接，`--no-open-browser` 禁止自动打开浏览器。whoami 交互信息写入 stderr，保持 JSON 输出可解析。
- 命令默认超时 10 分钟。设备轮询同时受会话有效期限制，默认间隔 6 秒，收到 slow_down 后增加 5 秒并遵守 Retry-After，单次请求超时后间隔加倍。取消、超时和会话过期分别提示，退出码不变。仅成功后更新目标 profile 的 access_token。
- 通过本地模拟服务验证设备优先、授权码回退、重定向、轮询退避、取消提示、凭证保护和 whoami 输出。未使用真实账号授权。
