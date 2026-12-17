# internal/oauth/
> L2 | 父级: /CLAUDE.md

## 成员清单
- `pkce.go`: PKCE 原语，提供 NewCodeVerifier / NewState（32 字节随机 → base64 raw-url，reader 可注入做确定性测试）/ S256Challenge（sha256 → base64rawurl）
- `pkce_test.go`: 覆盖 NewCodeVerifier（确定性种子 + 短 reader 错误）/ S256Challenge（RFC 7636 Appendix B 向量）
- `https.go` 校验 HTTPS 端点和每次重定向的目标，保留调用方的跳转策略，统一为出站请求添加 X-Make-Source 请求头。本机回调仍使用 HTTP。
- `discovery.go` 单跳获取授权服务器元数据，要求 token_endpoint 和至少一种授权端点。调用方根据 device_authorization_endpoint 是否存在选择授权方式。
- `device.go` 通过表单发起设备授权，使用完整 HTTPS 授权链接，按 interval 轮询令牌。未返回间隔时每 6 秒轮询，遇到 slow_down 增加间隔并遵守 Retry-After。单次请求超时后轮询间隔加倍，受命令超时及会话到期时间约束。
- `device_test.go` 覆盖设备授权表单、等待、退避、错误脱敏，以及主动取消、命令超时和会话过期的提示与错误类型。
- `discovery_test.go`: 覆盖端点解析、HTTP 错误、不安全端点、HTTPS 重定向及降级拦截，用 httptest 隔离网络
- `registration.go` 为授权码流程动态注册公开客户端，设备授权使用固定 client_id。
- `registration_test.go`: 覆盖 RegisterClient 请求体断言/成功解析/缺 client_id 错误，用 httptest 隔离网络
- `flow.go`: 登陆流程主原语，提供 Token / AuthorizationRequest / TokenExchangeRequest / CallbackServer 类型与 BuildAuthorizationURL（Resource 空则省略）/ ExchangeAuthorizationCode（authorization_code 换 token，解析 expires_in 为 Expiry）/ StartCallbackServer（绑定 127.0.0.1:0 空闲端口，返回 server + 动态 redirectURL；/callback 只认带 code 或 error 的真实回调，杂散空请求返 204 忽略，防 cap-1 channel 被空 state 毒化导致误报 state mismatch；成功页为极简 HTML 不泄露 URL）/ Wait（校验 state 取 code，分别提示取消和超时）/ OpenBrowser（跨平台打开 URL）
- `flow_test.go`: 覆盖 BuildAuthorizationURL query 断言 / ExchangeAuthorizationCode 表单与 Expiry / 回调成功、state 不匹配、取消与超时 + 忽略杂散空请求回归，用 httptest + 真实 loopback server

## 设计要点
- 纯协议原语，无 cobra、无持久化、无日志依赖；错误一律经 error 上抛，由 cmd/login.go 编排消费
- 动态端口（StartCallbackServer 绑 127.0.0.1:0）+ 每次注册新 client：两者互锁，消除固定端口与 client_id 持久化两个特殊情况
- 从 deps/contract-cli/internal/oauth 移植，砍掉 bot 的 tenant_access_token、protected-resource 两跳发现、slog.Logger

元数据发现、客户端注册与 token 交换请求统一携带 `X-Make-Source: cli`，供授权服务识别 CLI 来源。

[PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
